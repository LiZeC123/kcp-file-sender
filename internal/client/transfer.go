package client

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
	"github.com/LiZeC123/kcp-file-sender/internal/ui"
	"github.com/LiZeC123/kcp-file-sender/internal/vault"
)

// localPlan 是下载前的本地预检结果。
type localPlan struct {
	final  string
	part   string
	offset int64
	verify bool
	skip   bool
	reason string
}

// plan 按「只认自己写的 .kfs-part」的原则决定跳过 / 续传 / 重下。
func (c *Client) plan(rel string, size int64) (localPlan, error) {
	base := filepath.Base(filepath.FromSlash(rel))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return localPlan{}, fmt.Errorf("非法文件名: %q", rel)
	}
	final := filepath.Join(c.out, base)
	part := final + vault.PartSuffix

	if fi, err := os.Stat(part); err == nil && fi.Mode().IsRegular() {
		if fi.Size() > size {
			return localPlan{final: final, part: part, skip: true,
				reason: fmt.Sprintf("本地断点 %s 大于服务端 %s",
					ui.HumanSize(fi.Size()), ui.HumanSize(size))}, nil
		}
		return localPlan{final: final, part: part, offset: fi.Size()}, nil
	}

	if fi, err := os.Stat(final); err == nil && fi.Mode().IsRegular() {
		if fi.Size() == size {
			return localPlan{final: final, part: part, skip: true, reason: "本地已存在同大小文件"}, nil
		}
		return localPlan{final: final, part: part, skip: true,
			reason: fmt.Sprintf("本地已存在不同大小的文件（%s vs %s），请手动处理",
				ui.HumanSize(fi.Size()), ui.HumanSize(size))}, nil
	}

	return localPlan{final: final, part: part, offset: 0, verify: true}, nil
}

// Get 下载单个文件。size 来自 ls 或任务记录，用作预检依据。
func (c *Client) Get(rel string, size int64) error {
	plan, err := c.plan(rel, size)
	if err != nil {
		return err
	}
	if plan.skip {
		fmt.Printf("  - 跳过 %s（%s）\n", rel, plan.reason)
		return nil
	}

	c.mode.Store(modeTransfer)
	defer c.mode.Store(modeIdle)
	c.interrupted.Store(false)

	res, err := c.open(rel, plan.offset, plan.verify)
	if err != nil {
		return err
	}
	if res.Size < plan.offset {
		return fmt.Errorf("%s 服务端大小 %s 小于本地断点 %s",
			rel, ui.HumanSize(res.Size), ui.HumanSize(plan.offset))
	}
	return c.recv(res, plan)
}

func (c *Client) open(rel string, offset int64, verify bool) (protocol.OpenRes, error) {
	var zero protocol.OpenRes
	if err := c.write(protocol.TypeOpen, protocol.OpenReq{Rel: rel, Offset: offset, Verify: verify}); err != nil {
		return zero, err
	}
	rt, p, err := c.readFrame()
	if err != nil {
		return zero, err
	}
	if rt != protocol.TypeOpenRes {
		return zero, fmt.Errorf("意外的响应: %s", rt)
	}
	return protocol.Decode[protocol.OpenRes](p)
}

// recv 接收一个文件的全部 DATA 帧并写盘。
func (c *Client) recv(res protocol.OpenRes, plan localPlan) error {
	if err := os.MkdirAll(filepath.Dir(plan.part), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(plan.part, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	if err := f.Truncate(plan.offset); err != nil {
		return err
	}
	if _, err := f.Seek(plan.offset, io.SeekStart); err != nil {
		return err
	}

	// 只有从 0 开始的完整下载才校验摘要。
	var hasher hash.Hash
	if plan.verify && plan.offset == 0 {
		hasher = sha256.New()
	}

	prog := ui.NewProgress(res.Rel, res.Size)
	prog.Update(plan.offset)

	received := plan.offset
	for {
		t, p, err := c.readFrame()
		if err != nil {
			return err
		}
		switch t {
		case protocol.TypeData:
			if hasher != nil {
				hasher.Write(p)
			}
			if _, werr := f.Write(p); werr != nil {
				return werr
			}
			received += int64(len(p))
			prog.Update(received)

		case protocol.TypeDataEnd:
			end, decodeErr := protocol.Decode[protocol.DataEnd](p)
			if decodeErr != nil {
				return decodeErr
			}
			prog.Finish(received)

			// 双重判定：既看服务端报告的本次字节数，也看是否达到文件总大小。
			// 只比对 end.Bytes 会有漏洞——取消发生在发送第一个字节之前时
			// end.Bytes 与 received 都是 0，会被误判为完整传输。
			if end.Bytes != received-plan.offset || received != res.Size {
				return ErrInterrupted
			}

			if end.SHA256 != "" && hasher != nil {
				got := hex.EncodeToString(hasher.Sum(nil))
				if got != end.SHA256 {
					_ = os.Remove(plan.part)
					return fmt.Errorf("校验失败：期望 %s，实际 %s", end.SHA256, got)
				}
			}

			if err := f.Sync(); err != nil {
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			closed = true
			if err := os.Rename(plan.part, plan.final); err != nil {
				return err
			}
			fmt.Printf("  ✓ 已保存 %s（%s）\n", plan.final, ui.HumanSize(received))
			return nil

		default:
			return fmt.Errorf("传输中收到意外帧: %s", t)
		}
	}
}
