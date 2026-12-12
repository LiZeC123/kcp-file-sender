package client

import (
	"errors"
	"fmt"
	"strings"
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

	namePollInterval = 250 * time.Millisecond
	nameWaitTimeout  = 60 * time.Second
)

// 客户端当前所处的操作类型，决定 Ctrl-C 的行为。
const (
	modeIdle int32 = iota
	modeTransfer
	modeWatch
)

// ErrInterrupted 表示当前操作被用户中断。
var ErrInterrupted = errors.New("已中断")

// Asker 用于向用户提问。REPL 用标准输入实现；为 nil 时跳过全部提问，
// 采用默认行为（不改文件名、下载完成后自动传输）。
type Asker interface {
	Ask(prompt string) (string, error)
}

// Client 是一条到服务端的会话。
type Client struct {
	conn *kcp.UDPSession
	out  string
	last []protocol.Entry

	mode        atomic.Int32
	interrupted atomic.Bool
	closeOnce   sync.Once
	asker       Asker
}

// SetAsker 设置交互式提问器。
func (c *Client) SetAsker(a Asker) { c.asker = a }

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

// Wget 提交离线下载：等服务端推导出文件名后询问是否改名、是否自动传输，
// 然后按用户的选择继续跟踪或直接回到提示符。
func (c *Client) Wget(rawURL string) error {
	job, err := c.submit(rawURL)
	if err != nil {
		return err
	}
	fmt.Printf("  [%s] 已提交 %s\n", job.ID, rawURL)

	// 等待文件名推导。下载本身在服务端后台进行，这里只影响客户端的展示。
	c.mode.Store(modeWatch)
	job, err = c.awaitName(job)
	c.mode.Store(modeIdle)
	if err != nil {
		return err
	}

	if c.asker != nil {
		fmt.Printf("  服务端推导的文件名: %s\n", job.Name)
		fmt.Println("  （下载已在服务端后台进行，回答期间不会中断）")

		name, askErr := c.asker.Ask("  修改文件名（回车保持不变）: ")
		if askErr == nil && name != "" {
			updated, renameErr := c.renameJob(job.ID, name)
			switch {
			case renameErr != nil:
				fmt.Printf("  改名失败: %v（文件保留为 %s）\n", renameErr, job.Name)
			case updated.Status == protocol.JobDone:
				job = updated
				fmt.Printf("  已改名为: %s\n", updated.Name)
			default:
				job = updated
				fmt.Printf("  已记录新文件名: %s（下载完成后生效）\n", updated.WantName)
			}
		}

		answer, askErr := c.asker.Ask("  下载完成后自动传输到本地? [Y/n] ")
		if askErr == nil && strings.EqualFold(answer, "n") {
			return c.backgroundHint(job)
		}
	}

	c.mode.Store(modeWatch)
	defer c.mode.Store(modeIdle)
	return c.follow(job)
}

// awaitName 轮询到服务端推导出文件名。超过 nameWaitTimeout 仍未拿到响应头就放弃，
// 任务继续留在服务端后台。
func (c *Client) awaitName(job protocol.Job) (protocol.Job, error) {
	announced := false
	deadline := time.Now().Add(nameWaitTimeout)
	for {
		if job.Name != "" || job.Status == protocol.JobDone || job.Status == protocol.JobFailed {
			break
		}
		if !announced {
			fmt.Println("  等待服务端解析文件名（下载在后台进行）...")
			announced = true
		}
		if time.Now().After(deadline) {
			return job, fmt.Errorf("服务端尚未拿到响应头（任务 %s 仍在后台进行，可用 wget %s 查看）", job.ID, job.ID)
		}
		if c.interrupted.Swap(false) {
			fmt.Printf("  任务 %s 仍在服务端下载，用 wget %s 查看\n", job.ID, job.ID)
			return job, ErrInterrupted
		}
		time.Sleep(namePollInterval)
		cur, err := c.query(job.ID, false)
		if err != nil {
			return job, err
		}
		job = cur
	}

	if job.Status == protocol.JobFailed {
		return job, fmt.Errorf("抓取失败: %s（任务 %s）", job.Err, job.ID)
	}
	return job, nil
}

// backgroundHint 用于用户选择「不自动传输」后回到提示符。
func (c *Client) backgroundHint(job protocol.Job) error {
	cur, err := c.query(job.ID, false)
	if err == nil && cur.Status == protocol.JobDone {
		fmt.Printf("  任务 %s 已完成，输入 wget %s 传输到本地\n", job.ID, job.ID)
	} else {
		fmt.Printf("  任务 %s 在服务端继续下载，输入 wget %s 查看进度或传输\n", job.ID, job.ID)
	}
	return nil
}

// WgetJob 继续/重试/重新传输一个已有任务。
func (c *Client) WgetJob(id string) error {
	job, err := c.query(id, true)
	if err != nil {
		return err
	}
	if job.RenameErr != "" {
		fmt.Printf("  ! 改名失败: %s（文件保留为 %s）\n", job.RenameErr, job.Name)
	}
	if job.Status == protocol.JobDone {
		fmt.Printf("  = 任务已完成，传输 %s\n", job.Rel)
		return c.transferJob(job)
	}
	fmt.Printf("  [%s] %s\n", job.ID, statusText(job.Status))

	c.mode.Store(modeWatch)
	defer c.mode.Store(modeIdle)
	return c.follow(job)
}

func (c *Client) renameJob(id, name string) (protocol.Job, error) {
	var zero protocol.Job
	rt, p, err := c.call(protocol.TypeJobRename, protocol.JobRenameReq{ID: id, Name: name})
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

// follow 轮询任务进度，完成后自动传输到本地，并阻塞到传输结束。
func (c *Client) follow(job protocol.Job) error {
	var prog *ui.Progress
	var progTotal int64 = -2
	var progName string

	for {
		cur, err := c.query(job.ID, false)
		if err != nil {
			return err
		}

		// 改名生效后名字会变，需要重建进度条以显示新名字。
		if cur.Name != "" && (prog == nil || progTotal != cur.Total || progName != cur.Name) {
			prog = ui.NewProgress(cur.Name, cur.Total)
			progTotal = cur.Total
			progName = cur.Name
		}
		if prog != nil {
			prog.Update(cur.Done)
		}

		switch cur.Status {
		case protocol.JobDone:
			if prog != nil {
				prog.Finish(cur.Done)
			}
			if cur.RenameErr != "" {
				fmt.Printf("  ! 改名失败: %s（文件保留为 %s）\n", cur.RenameErr, cur.Name)
			}
			fmt.Printf("  ✓ 抓取完成（%s），开始传输\n", ui.HumanSize(cur.Done))
			return c.transferJob(cur)
		case protocol.JobFailed:
			if prog != nil {
				prog.Finish(cur.Done)
			}
			return fmt.Errorf("抓取失败: %s（任务 %s，可执行 wget %s 重试）", cur.Err, cur.ID, cur.ID)
		}

		if c.interrupted.Swap(false) {
			fmt.Printf("  任务 %s 仍在服务端下载，用 wget %s 查看\n", job.ID, job.ID)
			return ErrInterrupted
		}

		time.Sleep(pollInterval)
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
