package offline

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/logx"
	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
)

func testLogger(t *testing.T) *logx.Logger {
	t.Helper()
	l, err := logx.New(filepath.Join(t.TempDir(), "kfs.log"))
	if err != nil {
		t.Fatalf("logx.New: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("解析 %s: %v", s, err)
	}
	return u
}

func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"100.100.100.200", false},
		{"0.0.0.0", false},
		{"255.255.255.255", false},
		{"::1", false},
		{"fc00::1", false},
		{"fe80::1", false},
		{"2001:db8::1", false},
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2001:4860:4860::8888", true},
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("非法 IP: %s", c.ip)
		}
		if got := isPublicIP(ip); got != c.want {
			t.Fatalf("isPublicIP(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
}

func TestValidateURL(t *testing.T) {
	for _, s := range []string{"http://example.com/a", "https://example.com/a?b=c"} {
		if err := validateURL(mustURL(t, s)); err != nil {
			t.Fatalf("validateURL(%s): %v", s, err)
		}
	}
	for _, s := range []string{
		"ftp://example.com/a",
		"file:///etc/passwd",
		"http://user:pass@example.com/a",
		"magnet:?xt=urn:btih:x",
	} {
		if err := validateURL(mustURL(t, s)); err == nil {
			t.Fatalf("validateURL(%s) 应当报错", s)
		}
	}
}

func TestSanitizeName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"../../etc/passwd", "passwd"},
		{`a\b\c.mkv`, "c.mkv"},
		{"normal.iso", "normal.iso"},
		{"a:b*c?.bin", "a_b_c_.bin"},
	}
	for _, c := range cases {
		if got := sanitizeName(c.in, "fallback.bin"); got != c.want {
			t.Fatalf("sanitizeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, in := range []string{"..", ".", "", "///"} {
		if got := sanitizeName(in, "fallback.bin"); got != "fallback.bin" {
			t.Fatalf("sanitizeName(%q) = %q, want fallback", in, got)
		}
	}
}

func TestSanitizeNameTruncates(t *testing.T) {
	long := strings.Repeat("a", 500) + ".mkv"
	got := sanitizeName(long, "fallback.bin")
	if len(got) > maxNameBytes {
		t.Fatalf("长度 %d 超过上限 %d", len(got), maxNameBytes)
	}
	if !strings.HasSuffix(got, ".mkv") {
		t.Fatalf("扩展名丢失: %q", got)
	}
}

func TestDeriveNameFromContentDisposition(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("Content-Disposition", `attachment; filename="report 2026.pdf"`)
	if got := deriveName(resp, mustURL(t, "https://example.com/ignored")); got != "report 2026.pdf" {
		t.Fatalf("deriveName = %q", got)
	}
}

func TestSubmitBlocksPrivateHost(t *testing.T) {
	m := New(t.TempDir(), testLogger(t), false)
	defer m.Shutdown()

	if _, err := m.Submit("http://127.0.0.1:9/x"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("期望 ErrBlocked，实际 %v", err)
	}
}

func TestSubmitRejectsBadScheme(t *testing.T) {
	m := New(t.TempDir(), testLogger(t), false)
	defer m.Shutdown()

	if _, err := m.Submit("ftp://example.com/x"); err == nil {
		t.Fatal("ftp 应当被拒绝")
	}
}

func TestCheckHostBlocksLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := checkHost(ctx, "localhost", false); !errors.Is(err, ErrBlocked) {
		t.Fatalf("期望 ErrBlocked，实际 %v", err)
	}
}

func TestFetchAndComplete(t *testing.T) {
	payload := []byte(strings.Repeat("kcp-file-sender", 4096))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="data.bin"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	root := t.TempDir()
	m := New(root, testLogger(t), true)
	defer m.Shutdown()

	job, err := m.Submit(srv.URL + "/download")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if job.Status != protocol.JobQueued {
		t.Fatalf("初始状态 = %q", job.Status)
	}

	final := waitJob(t, m, job.ID)
	if final.Status != protocol.JobDone {
		t.Fatalf("最终状态 = %q, err=%s", final.Status, final.Err)
	}
	if final.Name != "data.bin" {
		t.Fatalf("文件名 = %q", final.Name)
	}

	abs := filepath.Join(root, filepath.FromSlash(final.Rel))
	got, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("读取产物: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("内容不一致: %d vs %d 字节", len(got), len(payload))
	}
	if final.SHA256 == "" {
		t.Fatal("完整下载应当有摘要")
	}
}

func TestSubmitDedupesActiveJob(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Header().Set("Content-Length", "4")
		_, _ = w.Write([]byte("abcd"))
	}))
	defer srv.Close()

	m := New(t.TempDir(), testLogger(t), true)

	a, err := m.Submit(srv.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Submit(srv.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Fatalf("同一 URL 应复用任务: %s vs %s", a.ID, b.ID)
	}

	close(release)
	waitJob(t, m, a.ID)
	m.Shutdown()
}

func waitJob(t *testing.T, m *Manager, id string) protocol.Job {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		j, err := m.Get(id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if j.Status == protocol.JobDone || j.Status == protocol.JobFailed {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 %s 超时未完成", id)
	return protocol.Job{}
}

func TestRenameWhileRunningAppliesOnDone(t *testing.T) {
	payload := []byte(strings.Repeat("x", 4096))
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="orig.bin"`)
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	root := t.TempDir()
	m := New(root, testLogger(t), true)
	defer m.Shutdown()

	job, err := m.Submit(srv.URL + "/x")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	job = waitForName(t, m, job.ID)
	if job.Name != "orig.bin" {
		t.Fatalf("name = %q", job.Name)
	}

	updated, err := m.Rename(job.ID, "custom.bin")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if updated.WantName != "custom.bin" {
		t.Fatalf("want_name = %q", updated.WantName)
	}

	close(release)
	final := waitJob(t, m, job.ID)
	if final.Status != protocol.JobDone {
		t.Fatalf("status = %q, err=%s", final.Status, final.Err)
	}
	if final.Name != "custom.bin" {
		t.Fatalf("最终文件名 = %q", final.Name)
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(final.Rel))); statErr != nil {
		t.Fatalf("新文件不存在: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, DirName, job.ID, "orig.bin")); !os.IsNotExist(statErr) {
		t.Fatal("原名文件不应存在")
	}
}

func TestRenameAfterDone(t *testing.T) {
	payload := []byte("hello")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="a.bin"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	root := t.TempDir()
	m := New(root, testLogger(t), true)
	defer m.Shutdown()

	job, err := m.Submit(srv.URL + "/a")
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, m, job.ID)
	if final.Status != protocol.JobDone {
		t.Fatalf("status = %q", final.Status)
	}

	updated, err := m.Rename(final.ID, "b.bin")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if updated.Name != "b.bin" || updated.Rel == final.Rel {
		t.Fatalf("改名未生效: %+v", updated)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(updated.Rel))); err != nil {
		t.Fatalf("新文件不存在: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(final.Rel))); !os.IsNotExist(err) {
		t.Fatal("旧文件不应存在")
	}
}

func TestRenameConflictKeepsOriginal(t *testing.T) {
	payload := []byte("hello")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="a.bin"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	root := t.TempDir()
	m := New(root, testLogger(t), true)
	defer m.Shutdown()

	job, err := m.Submit(srv.URL + "/a")
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, m, job.ID)

	jobDir := filepath.Dir(filepath.Join(root, filepath.FromSlash(final.Rel)))
	if err := os.WriteFile(filepath.Join(jobDir, "taken.bin"), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Rename(final.ID, "taken.bin"); !errors.Is(err, ErrNameConflict) {
		t.Fatalf("期望 ErrNameConflict，实际 %v", err)
	}

	got, err := m.Get(final.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != final.Name {
		t.Fatalf("冲突后应保留原名 %q，实际 %q", final.Name, got.Name)
	}
	if got.RenameErr == "" {
		t.Fatal("应当记录 rename_err")
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(final.Rel))); err != nil {
		t.Fatalf("原文件必须保留: %v", err)
	}
}

func TestRenameInvalidName(t *testing.T) {
	m := New(t.TempDir(), testLogger(t), true)
	defer m.Shutdown()

	// 任务不需要真实存在，校验发生在查表之前。
	for _, name := range []string{"", "   ", "../x", "a/b", `a\b`, ".", "..", "x.kfs-part", strings.Repeat("a", 201)} {
		if _, err := m.Rename("any", name); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("Rename(%q) 期望 ErrInvalidName，实际 %v", name, err)
		}
	}
}

func waitForName(t *testing.T, m *Manager, id string) protocol.Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		j, err := m.Get(id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if j.Name != "" {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待文件名超时")
	return protocol.Job{}
}
