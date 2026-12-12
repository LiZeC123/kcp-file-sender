package server

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"os"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/kcpcfg"
	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
)

// sendFile 从 offset 开始把文件流式发给客户端，结束时发送 DATA_END。
//
// 传输期间不接受除 CANCEL 以外的帧；CANCEL 会立即以 DATA_END 收尾，
// 客户端据此判断为「被中断」而不是「传输完整」。
func (s *Server) sendFile(sess *session, f *os.File, rel string, offset, size int64, verify bool) {
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			s.log.Errorf("%s SEEK %s 失败: %v", sess.tag(), rel, err)
			sess.fail(protocol.CodeInternal, "定位文件失败")
			return
		}
	}

	// 只有从 0 开始的完整传输才计算摘要；续传的摘要会覆盖不到前缀。
	var hasher hash.Hash
	if verify && offset == 0 {
		hasher = sha256.New()
	}

	start := time.Now()
	sent := int64(0)
	remaining := size - offset
	buf := make([]byte, kcpcfg.Chunk)

	s.log.Infof("%s GET %s offset=%d size=%d", sess.tag(), rel, offset, size)

	for sent < remaining {
		// 传输期间只关心 CANCEL
		select {
		case fr, ok := <-sess.frames:
			if !ok {
				return
			}
			if fr.t == protocol.TypeCancel {
				s.log.Infof("%s CANCEL %s 已发送 %d 字节", sess.tag(), rel, sent)
				_ = sess.writeJSON(protocol.TypeDataEnd, protocol.DataEnd{Bytes: sent})
				return
			}
		default:
		}

		want := remaining - sent
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		n, rerr := f.Read(buf[:want])
		if n > 0 {
			if hasher != nil {
				hasher.Write(buf[:n])
			}
			if err := sess.writeRaw(protocol.TypeData, buf[:n]); err != nil {
				s.log.Warnf("%s 发送 %s 失败: %v", sess.tag(), rel, err)
				return
			}
			sent += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			s.log.Errorf("%s 读取 %s 失败: %v", sess.tag(), rel, rerr)
			sess.fail(protocol.CodeInternal, "读取文件失败")
			return
		}
	}

	sum := ""
	if hasher != nil {
		sum = hex.EncodeToString(hasher.Sum(nil))
	}
	if err := sess.writeJSON(protocol.TypeDataEnd, protocol.DataEnd{Bytes: sent, SHA256: sum}); err != nil {
		s.log.Warnf("%s 发送 DATA_END 失败: %v", sess.tag(), err)
		return
	}

	elapsed := time.Since(start)
	rate := 0.0
	if sec := elapsed.Seconds(); sec > 0 {
		rate = float64(sent) / sec / 1024 / 1024
	}
	s.log.Infof("%s DONE %s 本次=%d 累计=%d/%d 耗时=%s 速率=%.2fMiB/s",
		sess.tag(), rel, sent, offset+sent, size,
		elapsed.Round(time.Millisecond), rate)
}
