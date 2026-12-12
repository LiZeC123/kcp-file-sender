// Package server 实现常驻服务端：接受连接、列目录、发送文件、管理离线任务。
package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"

	"github.com/LiZeC123/kcp-file-sender/internal/kcpcfg"
	"github.com/LiZeC123/kcp-file-sender/internal/logx"
	"github.com/LiZeC123/kcp-file-sender/internal/offline"
	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
	"github.com/LiZeC123/kcp-file-sender/internal/vault"
)

const (
	maxConn        = 64
	maxConnPerIP   = 8
	maxListEntries = 5000
	maxListBytes   = 512 << 10

	firstFrameTimeout = 30 * time.Second
	cmdIdleTimeout    = 15 * time.Minute
	writeFrameTimeout = 2 * time.Minute

	shutdownTimeout = 30 * time.Second
	shutdownGrace   = 1 * time.Second
)

// Config 是服务端配置。大部分参数在代码里写死，这里只保留真正需要外部决定的。
type Config struct {
	Root    string
	Listen  string
	Port    int
	MinSize int64

	// AllowPrivate 仅供测试放行 127.0.0.1（httptest），不暴露为命令行参数。
	AllowPrivate bool
}

// Server 是服务端实例。
type Server struct {
	cfg   Config
	log   *logx.Logger
	vault *vault.Vault
	block kcp.BlockCrypt
	jobs  *offline.Manager
	lis   *kcp.Listener

	sem   chan struct{}
	ipMu  sync.Mutex
	ipCnt map[string]int

	mu       sync.Mutex
	sessions map[*session]struct{}

	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

// New 构造服务端。
func New(cfg Config, block kcp.BlockCrypt, logger *logx.Logger) (*Server, error) {
	v, err := vault.New(cfg.Root)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:      cfg,
		log:      logger,
		vault:    v,
		block:    block,
		sem:      make(chan struct{}, maxConn),
		ipCnt:    make(map[string]int),
		sessions: make(map[*session]struct{}),
		done:     make(chan struct{}),
	}
	s.jobs = offline.New(v.Root(), logger, cfg.AllowPrivate)
	return s, nil
}

// Listen 绑定 KCP 端口。
func (s *Server) Listen() error {
	addr := net.JoinHostPort(s.cfg.Listen, strconv.Itoa(s.cfg.Port))
	lis, err := kcp.ListenWithOptions(addr, s.block, kcpcfg.FECData, kcpcfg.FECParity)
	if err != nil {
		return fmt.Errorf("KCP 监听失败: %w", err)
	}
	s.lis = lis
	s.log.Infof("服务端启动 监听=%s 根目录=%s 最小文件=%dMiB 协议=v%d 版本=%s",
		lis.Addr(), s.vault.Root(), s.cfg.MinSize>>20, protocol.Version, protocol.ProductVersion)
	s.log.Infof("离线下载目录=%s workers=%d 队列=%d",
		offline.DirName, offline.Workers, offline.QueueSize)
	return nil
}

// Addr 返回实际监听地址。
func (s *Server) Addr() net.Addr {
	if s.lis == nil {
		return nil
	}
	return s.lis.Addr()
}

// Serve 运行 Accept 循环，直到 Shutdown 关闭监听。
func (s *Server) Serve() error {
	for {
		conn, err := s.lis.AcceptKCP()
		if err != nil {
			select {
			case <-s.done:
				return nil
			default:
			}
			s.log.Errorf("Accept 失败: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serve(conn)
		}()
	}
}

func (s *Server) serve(conn *kcp.UDPSession) {
	ip := hostOf(conn.RemoteAddr())
	if !s.acquire(ip) {
		s.log.Warnf("拒绝连接 ip=%s：超过并发上限", ip)
		_ = conn.Close()
		return
	}
	defer s.release(ip)

	sess := newSession(s, conn)
	s.addSession(sess)
	defer s.removeSession(sess)
	defer sess.close()

	kcpcfg.Apply(conn)
	go sess.readLoop()

	f, err := sess.next(firstFrameTimeout)
	if err != nil {
		s.log.Warnf("%s 首帧失败: %v", sess.tag(), err)
		return
	}
	if f.t != protocol.TypeHello {
		s.log.Warnf("%s 首帧不是 HELLO（收到 %s）", sess.tag(), f.t)
		sess.fail(protocol.CodeBadRequest, "首帧必须是 HELLO")
		return
	}
	hello, err := protocol.Decode[protocol.Hello](f.p)
	if err != nil {
		s.log.Warnf("%s HELLO 解析失败: %v", sess.tag(), err)
		sess.fail(protocol.CodeBadRequest, "HELLO 参数非法")
		return
	}
	if hello.Ver != protocol.Version {
		s.log.Warnf("%s 协议版本不匹配: %d", sess.tag(), hello.Ver)
		sess.fail(protocol.CodeProtocolMismatch,
			fmt.Sprintf("协议版本不匹配：服务端 v%d，客户端 v%d", protocol.Version, hello.Ver))
		return
	}
	if err := sess.writeJSON(protocol.TypeHelloAck, protocol.HelloAck{
		Ver:    protocol.Version,
		Server: protocol.ProductVersion,
	}); err != nil {
		s.log.Warnf("%s 发送 HELLO_ACK 失败: %v", sess.tag(), err)
		return
	}
	s.log.Infof("%s HELLO 协议=v%d 客户端=%s", sess.tag(), hello.Ver, hello.Client)

	for {
		f, err := sess.next(cmdIdleTimeout)
		if err != nil {
			if errors.Is(err, errTimeout) {
				s.log.Infof("%s 空闲超时，关闭会话", sess.tag())
			}
			return
		}
		if !s.dispatch(sess, f) {
			return
		}
	}
}

// Shutdown 幂等地关闭服务端。
func (s *Server) Shutdown() {
	s.once.Do(func() {
		s.log.Infof("开始关闭服务端")
		close(s.done)
		if s.lis != nil {
			_ = s.lis.Close()
		}
		s.closeSessions()
		s.jobs.Shutdown()
		s.log.Infof("服务端关闭完成")
	})
}

// Wait 等待所有会话退出，最多等 d。
func (s *Server) Wait(d time.Duration) {
	finished := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(d):
		s.log.Warnf("等待会话退出超时（%s）", d)
	}
}

func (s *Server) acquire(ip string) bool {
	select {
	case s.sem <- struct{}{}:
	default:
		return false
	}
	s.ipMu.Lock()
	if s.ipCnt[ip] >= maxConnPerIP {
		s.ipMu.Unlock()
		<-s.sem
		return false
	}
	s.ipCnt[ip]++
	s.ipMu.Unlock()
	return true
}

func (s *Server) release(ip string) {
	s.ipMu.Lock()
	if s.ipCnt[ip] > 1 {
		s.ipCnt[ip]--
	} else {
		delete(s.ipCnt, ip)
	}
	s.ipMu.Unlock()
	<-s.sem
}

func (s *Server) addSession(sess *session) {
	s.mu.Lock()
	s.sessions[sess] = struct{}{}
	s.mu.Unlock()
}

func (s *Server) removeSession(sess *session) {
	s.mu.Lock()
	delete(s.sessions, sess)
	s.mu.Unlock()
}

func (s *Server) closeSessions() {
	s.mu.Lock()
	list := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.Unlock()
	for _, sess := range list {
		sess.close()
	}
}

func hostOf(addr net.Addr) string {
	if addr == nil {
		return "?"
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

func newSessionID() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%06x", time.Now().UnixNano()&0xffffff)
	}
	return hex.EncodeToString(b[:])
}
