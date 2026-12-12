package offline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/vault"
)

// attempt 执行一次抓取尝试，返回最终大小与摘要（续传时摘要为空）。
func (m *Manager) attempt(ctx context.Context, j *job) (int64, string, error) {
	m.mu.Lock()
	rawURL := j.URL
	rel := j.Rel
	m.mu.Unlock()

	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, "", perm(fmt.Errorf("URL 解析失败: %w", err))
	}
	if err := validateURL(u); err != nil {
		return 0, "", perm(err)
	}

	attemptCtx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()

	// 只有已经确定目标文件名时才可能续传。
	var partPath string
	var have int64
	if rel != "" {
		partPath = m.absPath(rel) + vault.PartSuffix
		if fi, statErr := os.Stat(partPath); statErr == nil && fi.Mode().IsRegular() {
			have = fi.Size()
		}
	}

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, "", perm(err)
	}
	req.Header.Set("User-Agent", userAgent)
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}

	// 停滞看门狗：连续 stallTimeout 没有任何进展就取消本次尝试。
	watchdog := time.AfterFunc(stallTimeout, cancel)
	defer watchdog.Stop()

	resp, err := m.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	if resp.Body == nil {
		return 0, "", perm(errors.New("响应没有 body"))
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusRequestedRangeNotSatisfiable:
		return m.finishPartial(j, have)
	default:
		return 0, "", classifyHTTP(resp.StatusCode)
	}

	finalURL := resp.Request.URL
	if resp.StatusCode == http.StatusOK {
		have = 0
	}

	m.mu.Lock()
	if j.Name == "" {
		j.Name = deriveName(resp, finalURL)
		j.Rel = path.Join(DirName, j.ID, j.Name)
	}
	rel = j.Rel
	m.mu.Unlock()

	absFinal := m.absPath(rel)
	if err := os.MkdirAll(filepath.Dir(absFinal), 0o755); err != nil {
		return 0, "", perm(err)
	}
	if partPath == "" {
		partPath = absFinal + vault.PartSuffix
	}

	flags := os.O_CREATE | os.O_WRONLY
	if resp.StatusCode == http.StatusPartialContent && have > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
		have = 0
	}
	out, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		return 0, "", perm(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = out.Close()
		}
	}()

	total := int64(-1)
	if resp.ContentLength >= 0 {
		total = have + resp.ContentLength
	}
	m.mu.Lock()
	j.Total = total
	j.Done = have
	m.mu.Unlock()

	// 只有从 0 开始的完整下载才计算摘要；续传时前缀没有参与计算。
	var hasher hash.Hash
	if have == 0 {
		hasher = sha256.New()
	}

	written := have
	buf := make([]byte, chunkSize)
	for {
		if err := attemptCtx.Err(); err != nil {
			return 0, "", err
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if written+int64(n) > maxSize {
				return 0, "", perm(fmt.Errorf("超过单文件上限 %d 字节", int64(maxSize)))
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				return 0, "", perm(werr)
			}
			if hasher != nil {
				hasher.Write(buf[:n])
			}
			written += int64(n)
			watchdog.Reset(stallTimeout)
			m.mu.Lock()
			j.Done = written
			m.mu.Unlock()
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, "", rerr
		}
	}

	if total >= 0 && written != total {
		return 0, "", fmt.Errorf("长度不一致：期望 %d，实际 %d", total, written)
	}

	if err := out.Sync(); err != nil {
		return 0, "", perm(err)
	}
	if err := out.Close(); err != nil {
		return 0, "", perm(err)
	}
	closed = true

	if err := os.Rename(partPath, absFinal); err != nil {
		return 0, "", perm(err)
	}
	syncDir(filepath.Dir(absFinal))

	sha := ""
	if hasher != nil {
		sha = hex.EncodeToString(hasher.Sum(nil))
	}
	return written, sha, nil
}

// finishPartial 处理 416：本地 .part 已经不短于远端文件，直接完成。
func (m *Manager) finishPartial(j *job, have int64) (int64, string, error) {
	m.mu.Lock()
	rel := j.Rel
	m.mu.Unlock()
	if rel == "" || have <= 0 {
		return 0, "", perm(errors.New("服务端返回 416，但本地没有可用断点"))
	}
	part := m.absPath(rel) + vault.PartSuffix
	final := m.absPath(rel)
	if err := os.Rename(part, final); err != nil {
		return 0, "", perm(err)
	}
	syncDir(filepath.Dir(final))
	return have, "", nil
}

func (m *Manager) absPath(rel string) string {
	return filepath.Join(m.root, filepath.FromSlash(rel))
}

// classifyHTTP 区分可重试与不可重试的 HTTP 状态。
func classifyHTTP(code int) error {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("HTTP %d", code)
	default:
		return perm(fmt.Errorf("HTTP %d %s", code, http.StatusText(code)))
	}
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
