package client

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"

	"github.com/LiZeC123/kcp-file-sender/internal/kcpcfg"
	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
	"github.com/LiZeC123/kcp-file-sender/internal/ui"
)

const (
	helloAckTimeout  = 10 * time.Second
	readFrameTimeout = 2 * time.Minute
	pollInterval     = 1 * time.Second
	byeGrace         = 500 * time.Millisecond
)

// 客户端当前所处的操作类型，决定 Ctrl-C 的行为。
const (
	modeIdle int32 = iota
	modeTransfer
	modeWatch
)

// ErrInterrupted 表示当前操作被用户中断。
var ErrInterrupted = errors.New("已中断")

// Client 是一条到服务端的会话。
type Client struct {
	conn *kcp.UDPSession
	out  string
	last []protocol.Entry

	mode        atomic.Int32
	interrupted atomic.Bool
	closeOnce   sync.Once
}

// Dial 建立连接并完成 HELLO 握手。
func Dial(addr string, token []byte, outDir string) (*Client, error) {
	block, err := kcpcfg.BlockCrypt(token)
	if err != nil {
		return nil, err
	}
	conn, err := kcp.DialWithOptions(addr, block, kcpcfg.FECData, kcpcfg.FECParity)
	if err != nil {
		return nil, fmt.Errorf("创建连接失败: %w", err)
	}
	kcpcfg.Apply(conn)

	c := &Client{conn: conn, out: outDir}

	if err := protocol.WriteJSON(conn, protocol.TypeHello, protocol.Hello{
		Ver:    protocol.Version,
		Client: protocol.ProductVersion,
	}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("发送 HELLO 失败: %w", err)
	}

	start := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(helloAckTimeout))
	t, p, readErr := protocol.ReadFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if readErr != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("连接失败：检查 token、端口与防火墙（token 不正确时服务端不会响应）: %w", readErr)
	}
	if t == protocol.TypeError {
		e, _ := protocol.Decode[protocol.Error](p)
		_ = conn.Close()
		return nil, e
	}
	if t != protocol.TypeHelloAck {
		_ = conn.Close()
		return nil, fmt.Errorf("意外的响应: %s", t)
	}
	ack, decodeErr := protocol.Decode[protocol.HelloAck](p)
	if decodeErr != nil {
		_ = conn.Close()
		return nil, decodeErr
	}
	if ack.Ver != protocol.Version {
		_ = conn.Close()
		return nil, fmt.Errorf("协议版本不匹配：服务端 v%d，客户端 v%d", ack.Ver, protocol.Version)
	}

	fmt.Printf("已连接 %s（协议 v%d，RTT %s）\n", addr, ack.Ver, time.Since(start).Round(time.Millisecond))
	return c, nil
}

// Bye 通知服务端本次会话结束并关闭连接。
func (c *Client) Bye() {
	c.closeOnce.Do(func() {
		_ = c.write(protocol.TypeBye, nil)
		time.Sleep(byeGrace)
		_ = c.conn.Close()
	})
}

// Close 与 Bye 等价。
func (c *Client) Close() { c.Bye() }

func (c *Client) readFrame() (protocol.Type, []byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(readFrameTimeout))
	t, p, err := protocol.ReadFrame(c.conn)
	if err != nil {
		return 0, nil, err
	}
	if t == protocol.TypeError {
		e, decodeErr := protocol.Decode[protocol.Error](p)
		if decodeErr != nil {
			return t, p, fmt.Errorf("服务端返回了无法解析的错误")
		}
		return t, p, e
	}
	return t, p, nil
}

func (c *Client) write(t protocol.Type, v any) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(readFrameTimeout))
	return protocol.WriteJSON(c.conn, t, v)
}

func (c *Client) call(t protocol.Type, req any) (protocol.Type, []byte, error) {
	if err := c.write(t, req); err != nil {
		return 0, nil, err
	}
	return c.readFrame()
}

// List 列出目录，并记住结果供 get 使用。
func (c *Client) List(path string) (protocol.ListRes, error) {
	var zero protocol.ListRes
	rt, p, err := c.call(protocol.TypeList, protocol.ListReq{Path: path})
	if err != nil {
		return zero, err
	}
	if rt != protocol.TypeListRes {
		return zero, fmt.Errorf("意外的响应: %s", rt)
	}
	res, err := protocol.Decode[protocol.ListRes](p)
	if err != nil {
		return zero, err
	}
	c.last = res.Files
	return res, nil
}

// Jobs 返回全部离线任务。
func (c *Client) Jobs() ([]protocol.Job, error) {
	rt, p, err := c.call(protocol.TypeJobList, nil)
	if err != nil {
		return nil, err
	}
	if rt != protocol.TypeJobListRes {
		return nil, fmt.Errorf("意外的响应: %s", rt)
	}
	res, err := protocol.Decode[protocol.JobListRes](p)
	if err != nil {
		return nil, err
	}
	return res.Jobs, nil
}

func (c *Client) submit(url string) (protocol.Job, error) {
	var zero protocol.Job
	rt, p, err := c.call(protocol.TypeJobSubmit, protocol.JobSubmitReq{URL: url})
	if err != nil {
		return zero, err
	}
	if rt != protocol.TypeJobRes {
		return zero, fmt.Errorf("意外的响应: %s", rt)
	}
	res, err := protocol.Decode[protocol.JobRes](p)
	if err != nil {
		return zero, err
	}
	return res.Job, nil
}

func (c *Client) query(id string, retry bool) (protocol.Job, error) {
	var zero protocol.Job
	rt, p, err := c.call(protocol.TypeJobQuery, protocol.JobQueryReq{ID: id, Retry: retry})
	if err != nil {
		return zero, err
	}
	if rt != protocol.TypeJobRes {
		return zero, fmt.Errorf("意外的响应: %s", rt)
	}
	res, err := protocol.Decode[protocol.JobRes](p)
	if err != nil {
		return zero, err
	}
	return res.Job, nil
}

// ShutdownServer 请求服务端关闭。
func (c *Client) ShutdownServer() error {
	if err := c.write(protocol.TypeShutdown, nil); err != nil {
		return err
	}
	rt, p, err := c.readFrame()
	if err != nil {
		// 服务端可能已经直接断开，这在语义上等同于关闭成功。
		return nil
	}
	if rt == protocol.TypeShutdownAck {
		ack, decodeErr := protocol.Decode[protocol.ShutdownAck](p)
		if decodeErr != nil {
			return decodeErr
		}
		if ack.OK {
			return nil
		}
	}
	return fmt.Errorf("意外的响应: %s", rt)
}

// Wget 提交一个离线下载并跟踪到本地落盘。
func (c *Client) Wget(rawURL string) error {
	job, err := c.submit(rawURL)
	if err != nil {
		return err
	}
	fmt.Printf("  [%s] 已提交 %s\n", job.ID, rawURL)
	return c.watch(job)
}

// WgetJob 继续/重试/重新传输一个已有任务。
func (c *Client) WgetJob(id string) error {
	job, err := c.query(id, true)
	if err != nil {
		return err
	}
	if job.Status == protocol.JobDone {
		fmt.Printf("  = 任务已完成，重新传输 %s\n", job.Rel)
		return c.transferJob(job)
	}
	fmt.Printf("  [%s] %s\n", job.ID, statusText(job.Status))
	return c.watch(job)
}

// watch 轮询任务进度，完成后自动传输。
func (c *Client) watch(job protocol.Job) error {
	c.mode.Store(modeWatch)
	defer c.mode.Store(modeIdle)

	var prog *ui.Progress
	var progTotal int64 = -2

	for {
		time.Sleep(pollInterval)

		if c.interrupted.Swap(false) {
			fmt.Printf("  任务 %s 仍在服务端下载，重连后用 wget %s 查看\n", job.ID, job.ID)
			return ErrInterrupted
		}

		cur, err := c.query(job.ID, false)
		if err != nil {
			return err
		}

		if cur.Name != "" && (prog == nil || progTotal != cur.Total) {
			prog = ui.NewProgress(cur.Name, cur.Total)
			progTotal = cur.Total
		}
		if prog != nil {
			prog.Update(cur.Done)
		}

		switch cur.Status {
		case protocol.JobDone:
			if prog != nil {
				prog.Finish(cur.Done)
			}
			fmt.Printf("  ✓ 抓取完成（%s），开始传输\n", ui.HumanSize(cur.Done))
			return c.transferJob(cur)
		case protocol.JobFailed:
			if prog != nil {
				prog.Finish(cur.Done)
			}
			return fmt.Errorf("抓取失败: %s（任务 %s，可执行 wget %s 重试）", cur.Err, cur.ID, cur.ID)
		}
		job = cur
	}
}

func (c *Client) transferJob(j protocol.Job) error {
	if j.Rel == "" {
		return fmt.Errorf("任务 %s 没有可用文件", j.ID)
	}
	return c.Get(j.Rel, j.Done)
}

func statusText(s string) string {
	switch s {
	case protocol.JobQueued:
		return "排队中"
	case protocol.JobRunning:
		return "下载中"
	case protocol.JobDone:
		return "已完成"
	case protocol.JobFailed:
		return "失败"
	default:
		return s
	}
}
