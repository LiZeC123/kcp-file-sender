// kcp-file-sender 是一个基于 KCP 的常驻文件服务：服务端常驻，
// 客户端按需连接、执行指令、退出。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/client"
	"github.com/LiZeC123/kcp-file-sender/internal/kcpcfg"
	"github.com/LiZeC123/kcp-file-sender/internal/logx"
	"github.com/LiZeC123/kcp-file-sender/internal/server"
)

const logFileName = "kfs.log"

func main() {
	serverAddr := flag.String("server", "", "客户端：服务端地址（非空即客户端模式）")
	port := flag.Int("port", 13080, "监听/连接端口")
	outDir := flag.String("out", ".", "客户端：保存目录")
	tokenFile := flag.String("token-file", "", "共享密钥文件（两端必填）")
	rootPath := flag.String("path", ".", "服务端：根目录")
	minSizeMiB := flag.Int64("minsize", 60, "服务端：ls 的最小文件大小 (MiB)")
	listen := flag.String("listen", "0.0.0.0", "服务端：绑定地址")
	flag.Parse()

	if *tokenFile == "" {
		fmt.Fprintln(os.Stderr, "必须通过 -token-file 提供共享密钥（建议用 openssl rand -base64 48 生成）")
		os.Exit(1)
	}
	token, err := loadToken(*tokenFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取密钥失败: %v\n", err)
		os.Exit(1)
	}

	if *serverAddr != "" {
		runClient(*serverAddr, *port, *outDir, token)
		return
	}
	runServer(*rootPath, *listen, *port, *minSizeMiB, token)
}

func loadToken(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	token := bytes.TrimSpace(raw)
	if len(token) == 0 {
		return nil, fmt.Errorf("密钥文件为空")
	}
	if fi, statErr := os.Stat(path); statErr == nil && fi.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(os.Stderr, "警告: %s 权限过于宽松，建议 chmod 600\n", path)
	}
	return token, nil
}

func runServer(root, listen string, port int, minSizeMiB int64, token []byte) {
	logger, err := logx.New(logFileName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建日志 %s 失败: %v\n", logFileName, err)
		os.Exit(1)
	}
	defer logger.Close()

	block, err := kcpcfg.BlockCrypt(token)
	if err != nil {
		logger.Errorf("初始化加密失败: %v", err)
		fmt.Fprintf(os.Stderr, "初始化加密失败: %v\n", err)
		os.Exit(1)
	}

	srv, err := server.New(server.Config{
		Root:    root,
		Listen:  listen,
		Port:    port,
		MinSize: minSizeMiB * 1024 * 1024,
	}, block, logger)
	if err != nil {
		logger.Errorf("初始化服务端失败: %v", err)
		fmt.Fprintf(os.Stderr, "初始化服务端失败: %v\n", err)
		os.Exit(1)
	}
	if err := srv.Listen(); err != nil {
		logger.Errorf("监听失败: %v", err)
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	logAbs, _ := filepath.Abs(logFileName)
	fmt.Fprintf(os.Stderr, "kcp-file-sender 服务端已启动 %s\n", srv.Addr())
	fmt.Fprintf(os.Stderr, "日志: %s（每次启动清空）\n", logAbs)
	fmt.Fprintln(os.Stderr, "Ctrl-C 或客户端 shutdown 指令可关闭")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		logger.Infof("收到信号 %v，开始关闭", sig)
		srv.Shutdown()
	}()

	_ = srv.Serve()
	srv.Shutdown()
	srv.Wait(30 * time.Second)
	logger.Infof("服务端已退出")
}

func runClient(host string, port int, outDir string, token []byte) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "创建保存目录失败: %v\n", err)
		os.Exit(1)
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	c, err := client.Dial(addr, token, outDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}
	defer c.Close()

	c.Run()
}
