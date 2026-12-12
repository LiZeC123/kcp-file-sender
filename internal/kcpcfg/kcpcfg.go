// Package kcpcfg 集中管理 KCP 参数与传输加密。
package kcpcfg

import (
	"fmt"

	kcp "github.com/xtaci/kcp-go/v5"
	"golang.org/x/crypto/scrypt"
)

// 所有 KCP 参数都是常量：旧版的实测结论已经稳定，实际部署没有调整需求。
const (
	NoDelay   = 1
	Interval  = 10
	Resend    = 2
	NC        = 1
	Window    = 512
	MTU       = 1400
	FECData   = 0
	FECParity = 0

	// Chunk 是文件传输的单帧负载大小。
	Chunk = 64 * 1024
)

// scrypt 参数是协议的一部分，两端必须一致。
const (
	kdfSalt = "kcpfs/kdf"
	kdfN    = 16384
	kdfR    = 8
	kdfP    = 1
	kdfLen  = 32
)

// aeadOverhead 是 AES-GCM 每包的额外开销（12B nonce + 16B tag）。
// kcp-go 的 SetMtu 内部会自动扣掉它，这里只用于启动时的健全性检查。
const aeadOverhead = 28

// Apply 把 KCP 参数应用到会话。
func Apply(conn *kcp.UDPSession) {
	conn.SetNoDelay(NoDelay, Interval, Resend, NC)
	conn.SetWindowSize(Window, Window)
	conn.SetMtu(MTU)
}

// BlockCrypt 由 token 派生密钥，构造 AES-256-GCM 加密器。
//
// 这是本项目唯一的准入控制：没有 token 的客户端无法产生一个能被服务端解密的包，
// 因此连 KCP 会话都建立不起来。
func BlockCrypt(token []byte) (kcp.BlockCrypt, error) {
	if len(token) == 0 {
		return nil, fmt.Errorf("token 为空")
	}
	if MTU-aeadOverhead < 576 {
		return nil, fmt.Errorf("MTU %d 过小", MTU)
	}
	key, err := scrypt.Key(token, []byte(kdfSalt), kdfN, kdfR, kdfP, kdfLen)
	if err != nil {
		return nil, fmt.Errorf("派生密钥失败: %w", err)
	}
	return kcp.NewAESGCMCrypt(key)
}
