package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"

	"github.com/LiZeC123/kcp-file-sender/internal/kcpcfg"
	"github.com/LiZeC123/kcp-file-sender/internal/offline"
	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
	"github.com/LiZeC123/kcp-file-sender/internal/vault"
)

var errTimeout = errors.New("等待超时")

type frame struct {
	t protocol.Type
	p []byte
}

// session 是一条 KCP 会话。读由单独的 goroutine 负责，主协程从 frames 里取。
type session struct {
	srv  *Server
	conn *kcp.UDPSession
	id   string
	addr string
	peer string

	frames chan frame
	quit   chan struct{}
	once   sync.Once
}

func newSession(s *Server, conn *kcp.UDPSession) *session {
	return &session{
		srv:    s,
		conn:   conn,
		id:     newSessionID(),
		addr:   conn.RemoteAddr().String(),
		peer:   hostOf(conn.RemoteAddr()),
		frames: make(chan frame, 8),
		quit:   make(chan struct{}),
	}
}

func (s *session) tag() string {
	return "sid=" + s.id + " " + s.addr
}

func (s *session) readLoop() {
	defer close(s.frames)
	for {
		t, p, err := protocol.ReadFrame(s.conn)
		if err != nil {
			return
		}
		select {
		case s.frames <- frame{t: t, p: p}:
		case <-s.quit:
			return
		}
	}
}

func (s *session) next(d time.Duration) (frame, error) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case f, ok := <-s.frames:
		if !ok {
			return frame{}, io.EOF
		}
		return f, nil
	case <-timer.C:
		return frame{}, errTimeout
	case <-s.quit:
		return frame{}, io.EOF
	}
}

func (s *session) writeJSON(t protocol.Type, v any) error {
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeFrameTimeout))
	return protocol.WriteJSON(s.conn, t, v)
}

func (s *session) writeRaw(t protocol.Type, p []byte) error {
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeFrameTimeout))
	return protocol.WriteRaw(s.conn, t, p)
}

func (s *session) fail(code, msg string) {
	_ = s.writeJSON(protocol.TypeError, protocol.Error{Code: code, Msg: msg})
}

func (s *session) close() {
	s.once.Do(func() {
		close(s.quit)
		_ = s.conn.Close()
	})
}

func (s *Server) dispatch(sess *session, f frame) bool {
	switch f.t {
	case protocol.TypeList:
		s.handleList(sess, f.p)
	case protocol.TypeOpen:
		s.handleOpen(sess, f.p)
	case protocol.TypeJobSubmit:
		s.handleJobSubmit(sess, f.p)
	case protocol.TypeJobList:
		s.handleJobList(sess)
	case protocol.TypeJobQuery:
		s.handleJobQuery(sess, f.p)
	case protocol.TypeJobRename:
		s.handleJobRename(sess, f.p)
	case protocol.TypeBye:
		s.log.Infof("%s BYE", sess.tag())
		return false
	case protocol.TypeCancel:
		// 传输之外收到 CANCEL 直接忽略
		s.log.Warnf("%s 传输之外收到 CANCEL，忽略", sess.tag())
	case protocol.TypeShutdown:
		return s.handleShutdown(sess)
	default:
		s.log.Warnf("%s 未知帧 %s", sess.tag(), f.t)
		sess.fail(protocol.CodeBadRequest, "未知帧类型: "+f.t.String())
	}
	return true
}

// ---------------- ls ----------------

func (s *Server) handleList(sess *session, payload []byte) {
	req, err := protocol.Decode[protocol.ListReq](payload)
	if err != nil {
		sess.fail(protocol.CodeBadRequest, "LIST 参数解析失败")
		return
	}

	start := time.Now()
	dirs, files, total, truncated, err := s.list(req.Path)
	if err != nil {
		sess.fail(codeOf(err), err.Error())
		s.log.Warnf("%s LIST path=%q 失败: %v", sess.tag(), req.Path, err)
		return
	}
	if err := sess.writeJSON(protocol.TypeListRes, protocol.ListRes{
		Dirs:      dirs,
		Files:     files,
		Total:     total,
		Truncated: truncated,
	}); err != nil {
		s.log.Warnf("%s LIST 回包失败: %v", sess.tag(), err)
		return
	}

	shown := req.Path
	if shown == "" {
		shown = "."
	}
	s.log.Infof("%s LIST path=%q files=%d dirs=%d total=%d truncated=%v 耗时=%s",
		sess.tag(), shown, len(files), len(dirs), total, truncated,
		time.Since(start).Round(time.Millisecond))
}

func (s *Server) list(rel string) ([]string, []protocol.Entry, int, bool, error) {
	abs, err := s.vault.Resolve(rel)
	if err != nil {
		return nil, nil, 0, false, err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, nil, 0, false, err
	}

	// 直接指定到一个文件
	if fi.Mode().IsRegular() {
		if fi.Size() < s.cfg.MinSize {
			return nil, nil, 0, false, nil
		}
		if strings.HasSuffix(fi.Name(), vault.PartSuffix) {
			return nil, nil, 0, false, nil
		}
		r, relErr := s.vault.Rel(abs)
		if relErr != nil {
			return nil, nil, 0, false, relErr
		}
		return nil, []protocol.Entry{{Rel: r, Size: fi.Size()}}, 1, false, nil
	}
	if !fi.IsDir() {
		return nil, nil, 0, false, fmt.Errorf("%w: %s", vault.ErrNotRegular, rel)
	}

	dirs := make([]string, 0, 16)
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, nil, 0, false, err
	}
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name()+"/")
		}
	}
	sort.Strings(dirs)

	var files []protocol.Entry
	total := 0
	truncated := false
	budget := 0

	walkErr := filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // 跳过无权限/已消失的项
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		if info.Size() < s.cfg.MinSize {
			return nil
		}
		if strings.HasSuffix(d.Name(), vault.PartSuffix) {
			return nil
		}
		r, relErr := s.vault.Rel(p)
		if relErr != nil {
			return nil
		}
		total++
		if len(files) >= maxListEntries || budget >= maxListBytes {
			truncated = true
			return nil
		}
		files = append(files, protocol.Entry{Rel: r, Size: info.Size()})
		budget += len(r)
		return nil
	})
	if walkErr != nil {
		return nil, nil, 0, false, walkErr
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	return dirs, files, total, truncated, nil
}

// ---------------- get ----------------

func (s *Server) handleOpen(sess *session, payload []byte) {
	req, err := protocol.Decode[protocol.OpenReq](payload)
	if err != nil {
		sess.fail(protocol.CodeBadRequest, "OPEN 参数解析失败")
		return
	}

	f, fi, err := s.vault.Open(req.Rel)
	if err != nil {
		sess.fail(codeOf(err), err.Error())
		s.log.Warnf("%s OPEN %q 失败: %v", sess.tag(), req.Rel, err)
		return
	}
	defer f.Close()

	if req.Offset < 0 || req.Offset > fi.Size() {
		sess.fail(protocol.CodeOffsetInvalid,
			fmt.Sprintf("offset %d 非法（文件大小 %d）", req.Offset, fi.Size()))
		return
	}

	if err := sess.writeJSON(protocol.TypeOpenRes, protocol.OpenRes{
		Rel:   req.Rel,
		Size:  fi.Size(),
		Chunk: kcpcfg.Chunk,
	}); err != nil {
		return
	}
	s.sendFile(sess, f, req.Rel, req.Offset, fi.Size(), req.Verify)
}

// ---------------- wget ----------------

func (s *Server) handleJobSubmit(sess *session, payload []byte) {
	req, err := protocol.Decode[protocol.JobSubmitReq](payload)
	if err != nil {
		sess.fail(protocol.CodeBadRequest, "JOB_SUBMIT 参数解析失败")
		return
	}
	job, err := s.jobs.Submit(req.URL)
	if err != nil {
		sess.fail(codeOf(err), err.Error())
		s.log.Warnf("%s JOB_SUBMIT 失败 url=%s: %v", sess.tag(), req.URL, err)
		return
	}
	if err := sess.writeJSON(protocol.TypeJobRes, protocol.JobRes{Job: job}); err != nil {
		return
	}
}

func (s *Server) handleJobList(sess *session) {
	jobs := s.jobs.List()
	if err := sess.writeJSON(protocol.TypeJobListRes, protocol.JobListRes{Jobs: jobs}); err != nil {
		return
	}
	s.log.Infof("%s JOB_LIST 返回 %d 个任务", sess.tag(), len(jobs))
}

func (s *Server) handleJobQuery(sess *session, payload []byte) {
	req, err := protocol.Decode[protocol.JobQueryReq](payload)
	if err != nil {
		sess.fail(protocol.CodeBadRequest, "JOB_QUERY 参数解析失败")
		return
	}

	var job protocol.Job
	if req.Retry {
		job, err = s.jobs.Retry(req.ID)
	} else {
		job, err = s.jobs.Get(req.ID)
	}
	if err != nil {
		sess.fail(codeOf(err), err.Error())
		return
	}
	_ = sess.writeJSON(protocol.TypeJobRes, protocol.JobRes{Job: job})
}

// ---------------- 改名 ----------------

func (s *Server) handleJobRename(sess *session, payload []byte) {
	req, err := protocol.Decode[protocol.JobRenameReq](payload)
	if err != nil {
		sess.fail(protocol.CodeBadRequest, "JOB_RENAME 参数解析失败")
		return
	}
	job, err := s.jobs.Rename(req.ID, req.Name)
	if err != nil {
		sess.fail(codeOf(err), err.Error())
		s.log.Warnf("%s JOB_RENAME id=%s 失败: %v", sess.tag(), req.ID, err)
		return
	}
	_ = sess.writeJSON(protocol.TypeJobRes, protocol.JobRes{Job: job})
}

// ---------------- shutdown ----------------

func (s *Server) handleShutdown(sess *session) bool {
	s.log.Infof("%s SHUTDOWN 请求", sess.tag())
	if err := sess.writeJSON(protocol.TypeShutdownAck, protocol.ShutdownAck{OK: true}); err != nil {
		s.log.Warnf("%s SHUTDOWN 回执失败: %v", sess.tag(), err)
	}
	// 给 ACK 一点时间通过 KCP 送达客户端。
	time.Sleep(shutdownGrace)
	go s.Shutdown()
	return false
}

// ---------------- 错误映射 ----------------

func codeOf(err error) string {
	switch {
	case errors.Is(err, vault.ErrPath):
		return protocol.CodeForbiddenPath
	case errors.Is(err, vault.ErrNotFound):
		return protocol.CodeNotFound
	case errors.Is(err, vault.ErrNotRegular):
		return protocol.CodeNotRegular
	case errors.Is(err, offline.ErrBlocked):
		return protocol.CodeURLBlocked
	case errors.Is(err, offline.ErrJobLimit):
		return protocol.CodeJobLimit
	case errors.Is(err, offline.ErrJobNotFound):
		return protocol.CodeJobNotFound
	case errors.Is(err, offline.ErrNameConflict):
		return protocol.CodeNameConflict
	case errors.Is(err, offline.ErrInvalidName):
		return protocol.CodeBadRequest
	default:
		return protocol.CodeInternal
	}
}
