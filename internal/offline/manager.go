// Package offline 实现异步离线下载：提交 URL、后台抓取、进度查询、重试。
package offline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/logx"
	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
)

const (
	// DirName 是离线下载文件在 jail 根下的目录名。
	DirName = "_incoming"

	// Workers 是并发抓取数。
	Workers = 2
	// QueueSize 是等待队列长度。
	QueueSize    = 64
	maxSize      = 10 << 30 // 10 GiB
	jobTimeout   = 12 * time.Hour
	stallTimeout = 5 * time.Minute
	maxRetries   = 3
	maxRedirects = 5

	httpDialTimeout     = 30 * time.Second
	tlsHandshakeTimeout = 30 * time.Second
	respHeaderTimeout   = 2 * time.Minute

	chunkSize = 64 * 1024
	userAgent = "kcp-file-sender/2.0"
)

var (
	// ErrJobLimit 表示队列已满。
	ErrJobLimit = errors.New("离线下载队列已满")
	// ErrJobNotFound 表示任务不存在。
	ErrJobNotFound = errors.New("任务不存在")
)

// job 是任务的内部表示；对外只暴露内嵌的 protocol.Job。
type job struct {
	protocol.Job
	cancel context.CancelFunc
}

// Manager 管理全部离线任务。任务不持久化，进程重启即清空。
type Manager struct {
	root         string
	log          *logx.Logger
	client       *http.Client
	allowPrivate bool

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	wg     sync.WaitGroup

	mu    sync.Mutex
	jobs  map[string]*job
	order []string
	queue chan *job
}

// New 创建管理器并启动 worker。
//
// allowPrivate 仅供测试放行 127.0.0.1（httptest），不对应任何命令行参数。
func New(root string, logger *logx.Logger, allowPrivate bool) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		root:         root,
		log:          logger,
		allowPrivate: allowPrivate,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		jobs:         make(map[string]*job),
		queue:        make(chan *job, QueueSize),
	}
	m.client = m.newHTTPClient()
	for i := 0; i < Workers; i++ {
		m.wg.Add(1)
		go m.worker()
	}
	return m
}

func (m *Manager) newHTTPClient() *http.Client {
	tr := &http.Transport{
		// 显式禁用代理：不读 HTTP_PROXY/HTTPS_PROXY，避免代理代解析 DNS 绕过 SSRF 校验。
		Proxy:                 nil,
		DialContext:           newSafeDialer(m.allowPrivate).DialContext,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ResponseHeaderTimeout: respHeaderTimeout,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConnsPerHost:   2,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("重定向超过 %d 次", maxRedirects)
			}
			return validateURL(req.URL)
		},
	}
}

// Submit 提交一个 HTTP(S) 链接。若同一 URL 已在排队或下载中，直接返回已有任务。
func (m *Manager) Submit(rawURL string) (protocol.Job, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return protocol.Job{}, fmt.Errorf("URL 解析失败: %w", err)
	}
	if err := validateURL(u); err != nil {
		return protocol.Job{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := checkHost(ctx, u.Hostname(), m.allowPrivate); err != nil {
		return protocol.Job{}, err
	}

	m.mu.Lock()
	for _, id := range m.order {
		if j := m.jobs[id]; j.URL == rawURL &&
			(j.Status == protocol.JobQueued || j.Status == protocol.JobRunning) {
			snap := j.Job
			m.mu.Unlock()
			return snap, nil
		}
	}

	j := &job{}
	j.ID = newID()
	j.URL = rawURL
	j.Status = protocol.JobQueued
	j.Total = -1
	j.CreatedAt = time.Now().Unix()
	m.jobs[j.ID] = j
	m.order = append(m.order, j.ID)
	snap := j.Job
	m.mu.Unlock()

	select {
	case m.queue <- j:
	default:
		m.mu.Lock()
		delete(m.jobs, j.ID)
		m.dropOrderLocked(j.ID)
		m.mu.Unlock()
		return protocol.Job{}, ErrJobLimit
	}

	m.log.Infof("JOB_SUBMIT id=%s url=%s", j.ID, rawURL)
	return snap, nil
}

// Get 查询单个任务。
func (m *Manager) Get(id string) (protocol.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return protocol.Job{}, ErrJobNotFound
	}
	return j.Job, nil
}

// List 返回全部任务，按创建时间倒序。
func (m *Manager) List() []protocol.Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.Job, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		out = append(out, m.jobs[m.order[i]].Job)
	}
	return out
}

// Retry 重新入队一个失败的任务；其他状态原样返回。
func (m *Manager) Retry(id string) (protocol.Job, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return protocol.Job{}, ErrJobNotFound
	}
	if j.Status != protocol.JobFailed {
		snap := j.Job
		m.mu.Unlock()
		return snap, nil
	}
	j.Status = protocol.JobQueued
	j.Err = ""
	j.StartedAt = 0
	j.FinishedAt = 0
	snap := j.Job
	m.mu.Unlock()

	select {
	case m.queue <- j:
	default:
		m.mu.Lock()
		j.Status = protocol.JobFailed
		j.Err = ErrJobLimit.Error()
		m.mu.Unlock()
		return protocol.Job{}, ErrJobLimit
	}

	m.log.Infof("JOB_RETRY id=%s", id)
	return snap, nil
}

// Shutdown 取消所有任务并等待 worker 退出。
func (m *Manager) Shutdown() {
	m.once.Do(func() {
		close(m.done)
		m.cancel()

		m.mu.Lock()
		for _, j := range m.jobs {
			if j.cancel != nil {
				j.cancel()
			}
			if j.Status == protocol.JobQueued || j.Status == protocol.JobRunning {
				j.Status = protocol.JobFailed
				j.Err = "服务端关闭"
				j.FinishedAt = time.Now().Unix()
			}
		}
		m.mu.Unlock()
	})

	finished := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
	}
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		select {
		case <-m.done:
			return
		case j := <-m.queue:
			m.run(j)
		}
	}
}

func (m *Manager) run(j *job) {
	m.mu.Lock()
	if j.Status != protocol.JobQueued {
		m.mu.Unlock()
		return
	}
	j.Status = protocol.JobRunning
	j.StartedAt = time.Now().Unix()
	j.Done = 0
	m.mu.Unlock()

	m.log.Infof("JOB_START id=%s url=%s", j.ID, j.URL)

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			delay := retryDelay(attempt)
			m.log.Warnf("JOB_RETRY id=%s 第 %d 次，%s 后重试: %v", j.ID, attempt, delay, lastErr)
			select {
			case <-time.After(delay):
			case <-m.done:
				return
			}
		}

		ctx, cancel := context.WithCancel(m.ctx)
		m.mu.Lock()
		j.cancel = cancel
		m.mu.Unlock()

		size, sha, err := m.attempt(ctx, j)
		cancel()

		if err == nil {
			m.markDone(j, size, sha)
			return
		}
		lastErr = err
		if m.stopping() {
			return
		}
		if !retryable(err) {
			break
		}
	}
	m.markFailed(j, lastErr)
}

func (m *Manager) markDone(j *job, size int64, sha string) {
	m.mu.Lock()
	j.Status = protocol.JobDone
	j.Done = size
	j.Total = size
	j.SHA256 = sha
	j.FinishedAt = time.Now().Unix()
	name, started := j.Name, j.StartedAt
	m.mu.Unlock()

	elapsed := time.Duration(0)
	if started > 0 {
		elapsed = time.Since(time.Unix(started, 0))
	}
	rate := 0.0
	if sec := elapsed.Seconds(); sec > 0 {
		rate = float64(size) / sec / 1024 / 1024
	}
	m.log.Infof("JOB_DONE id=%s name=%q size=%d 耗时=%s 速率=%.2fMiB/s",
		j.ID, name, size, elapsed.Round(time.Second), rate)
}

func (m *Manager) markFailed(j *job, err error) {
	msg := "未知错误"
	if err != nil {
		msg = err.Error()
	}
	m.mu.Lock()
	j.Status = protocol.JobFailed
	j.Err = msg
	j.FinishedAt = time.Now().Unix()
	m.mu.Unlock()
	m.log.Errorf("JOB_FAIL id=%s url=%s err=%s", j.ID, j.URL, msg)
}

func (m *Manager) stopping() bool {
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

func (m *Manager) dropOrderLocked(id string) {
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			return
		}
	}
}

func newID() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%06x", time.Now().UnixNano()&0xffffff)
	}
	return hex.EncodeToString(b[:])
}

func retryDelay(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 5 * time.Second
	case 2:
		return 20 * time.Second
	default:
		return 60 * time.Second
	}
}

// permError 标记不可重试的错误。
type permError struct{ err error }

func (e *permError) Error() string { return e.err.Error() }
func (e *permError) Unwrap() error { return e.err }

func perm(err error) error { return &permError{err: err} }

func retryable(err error) bool {
	if err == nil {
		return false
	}
	var p *permError
	if errors.As(err, &p) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}
