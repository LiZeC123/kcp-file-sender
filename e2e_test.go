package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/client"
	"github.com/LiZeC123/kcp-file-sender/internal/kcpcfg"
	"github.com/LiZeC123/kcp-file-sender/internal/logx"
	"github.com/LiZeC123/kcp-file-sender/internal/server"
)

var testToken = []byte("test-token-0123456789abcdef")

type testEnv struct {
	srv    *server.Server
	addr   string
	root   string
	out    string
	served chan struct{}
}

func startServer(t *testing.T) *testEnv {
	t.Helper()

	root := t.TempDir()
	out := t.TempDir()
	logger, err := logx.New(filepath.Join(t.TempDir(), "kfs.log"))
	if err != nil {
		t.Fatalf("logx.New: %v", err)
	}

	block, err := kcpcfg.BlockCrypt(testToken)
	if err != nil {
		t.Fatalf("BlockCrypt: %v", err)
	}
	srv, err := server.New(server.Config{
		Root:         root,
		Listen:       "127.0.0.1",
		Port:         0,
		MinSize:      0,
		AllowPrivate: true,
	}, block, logger)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	served := make(chan struct{})
	go func() {
		_ = srv.Serve()
		close(served)
	}()

	t.Cleanup(func() {
		srv.Shutdown()
		srv.Wait(5 * time.Second)
		_ = logger.Close()
	})

	return &testEnv{srv: srv, addr: srv.Addr().String(), root: root, out: out, served: served}
}

func dial(t *testing.T, env *testEnv) *client.Client {
	t.Helper()
	c, err := client.Dial(env.addr, testToken, env.out)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestE2EListAndGet(t *testing.T) {
	env := startServer(t)

	payload := bytes.Repeat([]byte("0123456789"), 100_000) // 1 MB
	writeFile(t, filepath.Join(env.root, "sub", "a.bin"), payload)
	writeFile(t, filepath.Join(env.root, "b.bin"), []byte("small"))

	c := dial(t, env)

	res, err := c.List("")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.Total != 2 {
		t.Fatalf("Total = %d, want 2", res.Total)
	}
	if len(res.Files) != 2 || res.Files[0].Rel != "b.bin" || res.Files[1].Rel != "sub/a.bin" {
		t.Fatalf("文件列表 = %+v", res.Files)
	}

	if err := c.Get("sub/a.bin", int64(len(payload))); err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(env.out, "a.bin"))
	if err != nil {
		t.Fatalf("读取下载结果: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("内容不一致: %d vs %d", len(got), len(payload))
	}
}

func TestE2EResume(t *testing.T) {
	env := startServer(t)

	payload := bytes.Repeat([]byte("abcdefghij"), 100_000) // 1 MB
	writeFile(t, filepath.Join(env.root, "r.bin"), payload)

	// 预置断点：前 400 KB
	if err := os.WriteFile(filepath.Join(env.out, "r.bin.kfs-part"), payload[:400_000], 0o644); err != nil {
		t.Fatal(err)
	}

	c := dial(t, env)
	if err := c.Get("r.bin", int64(len(payload))); err != nil {
		t.Fatalf("Get: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(env.out, "r.bin"))
	if err != nil {
		t.Fatalf("读取下载结果: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("续传内容不一致: %d vs %d", len(got), len(payload))
	}
	if _, err := os.Stat(filepath.Join(env.out, "r.bin.kfs-part")); !os.IsNotExist(err) {
		t.Fatal(".kfs-part 应当已被重命名")
	}
}

func TestE2EEmptyFile(t *testing.T) {
	env := startServer(t)
	writeFile(t, filepath.Join(env.root, "empty.bin"), nil)

	c := dial(t, env)
	if err := c.Get("empty.bin", 0); err != nil {
		t.Fatalf("Get: %v", err)
	}
	fi, err := os.Stat(filepath.Join(env.out, "empty.bin"))
	if err != nil {
		t.Fatalf("空文件应当落盘: %v", err)
	}
	if fi.Size() != 0 {
		t.Fatalf("大小 = %d, want 0", fi.Size())
	}
}

func TestE2ESkipExisting(t *testing.T) {
	env := startServer(t)

	payload := []byte("already here")
	writeFile(t, filepath.Join(env.root, "s.bin"), payload)
	writeFile(t, filepath.Join(env.out, "s.bin"), payload)

	c := dial(t, env)
	if err := c.Get("s.bin", int64(len(payload))); err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(env.out, "s.bin"))
	if !bytes.Equal(got, payload) {
		t.Fatal("已存在同大小文件时不应改动内容")
	}
}

func TestE2EWget(t *testing.T) {
	env := startServer(t)

	payload := bytes.Repeat([]byte("wget-payload"), 10_000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="remote.iso"`)
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	c := dial(t, env)
	if err := c.Wget(upstream.URL + "/file"); err != nil {
		t.Fatalf("Wget: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(env.out, "remote.iso"))
	if err != nil {
		t.Fatalf("读取下载结果: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("内容不一致: %d vs %d", len(got), len(payload))
	}

	jobs, err := c.Jobs()
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Status != "done" {
		t.Fatalf("任务列表 = %+v", jobs)
	}
}

func TestE2EPathTraversalRejected(t *testing.T) {
	env := startServer(t)
	writeFile(t, filepath.Join(env.root, "ok.txt"), []byte("ok"))

	c := dial(t, env)

	// 通过正常命令无法构造越界路径，这里验证 vault 在服务端的兜底：
	// 直接让客户端对 .. 路径发起 LIST，服务端必须回 forbidden_path。
	_, err := c.List("../../etc")
	if err == nil {
		t.Fatal("越界路径应当被拒绝")
	}
}

func TestE2EShutdown(t *testing.T) {
	env := startServer(t)
	c := dial(t, env)

	if err := c.ShutdownServer(); err != nil {
		t.Fatalf("ShutdownServer: %v", err)
	}

	select {
	case <-env.served:
	case <-time.After(15 * time.Second):
		t.Fatal("服务端未在 15s 内退出")
	}
}

func TestE2EWrongToken(t *testing.T) {
	if testing.Short() {
		t.Skip("需要等待 HELLO 超时")
	}
	env := startServer(t)

	start := time.Now()
	_, err := client.Dial(env.addr, []byte("wrong-token-xxxxxxxxxxxxxxxx"), env.out)
	if err == nil {
		t.Fatal("错误 token 应当连接失败")
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("失败耗时过长: %v", elapsed)
	}
}

type scriptedAsker struct {
	answers []string
	pos     int
}

func (s *scriptedAsker) Ask(string) (string, error) {
	if s.pos >= len(s.answers) {
		return "", nil
	}
	a := s.answers[s.pos]
	s.pos++
	return a, nil
}

func TestE2EWgetRename(t *testing.T) {
	env := startServer(t)

	payload := bytes.Repeat([]byte("rename-me"), 2_000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="orig.bin"`)
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	c := dial(t, env)
	c.SetAsker(&scriptedAsker{answers: []string{"custom.bin", ""}})

	if err := c.Wget(upstream.URL + "/f"); err != nil {
		t.Fatalf("Wget: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(env.out, "custom.bin"))
	if err != nil {
		t.Fatalf("本地应保存为 custom.bin: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("内容不一致: %d vs %d", len(got), len(payload))
	}
	if _, err := os.Stat(filepath.Join(env.out, "orig.bin")); !os.IsNotExist(err) {
		t.Fatal("不应出现原名文件")
	}

	jobs, err := c.Jobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("任务列表异常: %v %+v", err, jobs)
	}
	if jobs[0].Name != "custom.bin" {
		t.Fatalf("服务端文件名 = %q", jobs[0].Name)
	}
}

func TestE2EWgetBackground(t *testing.T) {
	env := startServer(t)

	payload := bytes.Repeat([]byte("bg"), 2_000)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="bg.bin"`)
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	c := dial(t, env)
	c.SetAsker(&scriptedAsker{answers: []string{"", "n"}})

	if err := c.Wget(upstream.URL + "/bg"); err != nil {
		t.Fatalf("Wget: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.out, "bg.bin")); !os.IsNotExist(err) {
		t.Fatal("选择 n 后不应立即传输到本地")
	}

	jobs, err := c.Jobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("任务列表异常: %v %+v", err, jobs)
	}
	id := jobs[0].ID

	close(release)
	if err := c.WgetJob(id); err != nil {
		t.Fatalf("WgetJob: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(env.out, "bg.bin"))
	if err != nil {
		t.Fatalf("读取下载结果: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("内容不一致: %d vs %d", len(got), len(payload))
	}
}

func TestE2EWgetRenameWhileRunning(t *testing.T) {
	env := startServer(t)

	payload := bytes.Repeat([]byte("slow"), 4_000)
	release := make(chan struct{})
	var once sync.Once
	releaseFn := func() { once.Do(func() { close(release) }) }
	defer releaseFn()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="slow-orig.bin"`)
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	c := dial(t, env)
	c.SetAsker(&scriptedAsker{answers: []string{"slow-new.bin", ""}})

	// 抓取被上游阻塞，改名请求走「先登记、落盘后生效」的路径。
	go func() {
		time.Sleep(2 * time.Second)
		releaseFn()
	}()

	if err := c.Wget(upstream.URL + "/s"); err != nil {
		t.Fatalf("Wget: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(env.out, "slow-new.bin"))
	if err != nil {
		t.Fatalf("本地应保存为 slow-new.bin: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("内容不一致: %d vs %d", len(got), len(payload))
	}
	if _, err := os.Stat(filepath.Join(env.out, "slow-orig.bin")); !os.IsNotExist(err) {
		t.Fatal("不应出现原名文件")
	}

	jobs, err := c.Jobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("任务列表异常: %v %+v", err, jobs)
	}
	if jobs[0].Name != "slow-new.bin" {
		t.Fatalf("服务端文件名 = %q", jobs[0].Name)
	}
	if jobs[0].RenameErr != "" {
		t.Fatalf("不应有改名错误: %s", jobs[0].RenameErr)
	}
}
