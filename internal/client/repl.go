package client

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
	"github.com/LiZeC123/kcp-file-sender/internal/ui"
)

// Run 启动交互式 REPL，直到用户退出或连接断开。
func (c *Client) Run() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	go func() {
		for range sigCh {
			switch c.mode.Load() {
			case modeTransfer:
				// 传输中：通知服务端取消，收包循环会以 DATA_END 收尾。
				c.interrupted.Store(true)
				_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_ = protocol.WriteJSON(c.conn, protocol.TypeCancel, nil)
			case modeWatch:
				// 监听离线任务：只停止监听，服务端任务继续。
				c.interrupted.Store(true)
			default:
				c.Bye()
				fmt.Println()
				os.Exit(0)
			}
		}
	}()

	reader := bufio.NewReader(os.Stdin)
	c.SetAsker(stdinAsker{r: reader})
	for {
		fmt.Print("kfs> ")
		line, err := reader.ReadString('\n')
		if err != nil {
			c.Bye()
			fmt.Println()
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		switch strings.ToLower(fields[0]) {
		case "ls":
			c.cmdLS(fields[1:])
		case "get":
			c.cmdGet(fields[1:])
		case "wget":
			c.cmdWget(fields[1:])
		case "shutdown":
			c.cmdShutdown(reader)
		case "help", "?":
			printHelp()
		case "quit", "exit", "q":
			c.Bye()
			fmt.Println()
			return
		default:
			fmt.Printf("未知命令: %s（输入 help 查看）\n", fields[0])
		}
	}
}

func (c *Client) cmdLS(args []string) {
	pathArg := ""
	if len(args) > 0 {
		pathArg = args[0]
	}

	res, err := c.List(pathArg)
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		return
	}

	if len(res.Dirs) > 0 {
		fmt.Printf("目录 (%d): %s\n", len(res.Dirs), strings.Join(res.Dirs, "  "))
	}
	if res.Total == 0 {
		fmt.Println("（没有符合条件的文件）")
		return
	}

	var sum int64
	rows := make([][]string, 0, len(res.Files))
	for i, f := range res.Files {
		rows = append(rows, []string{fmt.Sprintf("[%d]", i+1), f.Rel, ui.HumanSize(f.Size)})
		sum += f.Size
	}

	if res.Truncated {
		fmt.Printf("文件 (共 %d 个，仅显示前 %d 个；请用 ls <子目录> 缩小范围):\n",
			res.Total, len(res.Files))
	} else {
		fmt.Printf("文件 (%d 个, 共 %s):\n", res.Total, ui.HumanSize(sum))
	}
	ui.Table([]string{"", "路径", "大小"}, rows)
}

func (c *Client) cmdGet(args []string) {
	if len(c.last) == 0 {
		fmt.Println("请先执行 ls")
		return
	}
	if len(args) == 0 {
		fmt.Println("用法: get <序号>，例如 get 1-4 7 / get all")
		return
	}

	seqs, err := ui.ParseSelection(strings.Join(args, " "), len(c.last))
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		return
	}

	entries := make([]protocol.Entry, len(seqs))
	for i, s := range seqs {
		entries[i] = c.last[s]
	}

	// 批次内同名检测：扁平落盘时，不同目录的同名文件会互相覆盖。
	dups := duplicateBasenames(entries)
	var conflicts []string
	for base, rels := range dups {
		conflicts = append(conflicts, fmt.Sprintf("%s  ←  %s", base, strings.Join(rels, " , ")))
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		fmt.Println("错误: 以下文件在 -out 目录下会互相覆盖，已取消本次下载：")
		for _, s := range conflicts {
			fmt.Println("  " + s)
		}
		fmt.Println("建议分批下载，或使用不同的 -out 目录。")
		return
	}

	var total int64
	for _, e := range entries {
		total += e.Size
	}
	fmt.Printf("选中 %d 个文件, 共 %s\n\n", len(entries), ui.HumanSize(total))

	var doneFiles int
	for _, e := range entries {
		err := c.Get(e.Rel, e.Size)
		switch {
		case err == nil:
			doneFiles++
		case errors.Is(err, ErrInterrupted):
			fmt.Println("  已中断；重新执行同样的 get 可从断点续传。")
			return
		default:
			fmt.Printf("  下载 %s 失败: %v\n", e.Rel, err)
			return
		}
	}
	fmt.Printf("\n全部完成: %d 个文件\n", doneFiles)
}

// duplicateBasenames 找出在扁平落盘后会落到同一个本地路径的文件。
func duplicateBasenames(entries []protocol.Entry) map[string][]string {
	groups := make(map[string][]string)
	for _, e := range entries {
		b := filepath.Base(filepath.FromSlash(e.Rel))
		groups[b] = append(groups[b], e.Rel)
	}
	conflicts := make(map[string][]string)
	for base, rels := range groups {
		if len(rels) > 1 {
			conflicts[base] = rels
		}
	}
	return conflicts
}

func (c *Client) cmdWget(args []string) {
	if len(args) == 0 {
		c.cmdJobs()
		return
	}

	arg := args[0]
	var err error
	if strings.Contains(arg, "://") {
		err = c.Wget(arg)
	} else {
		err = c.WgetJob(arg)
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrInterrupted):
		// watch 已经打印过提示
	default:
		fmt.Printf("错误: %v\n", err)
	}
}

func (c *Client) cmdJobs() {
	jobs, err := c.Jobs()
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		return
	}
	if len(jobs) == 0 {
		fmt.Println("没有离线任务")
		return
	}

	rows := make([][]string, 0, len(jobs))
	for _, j := range jobs {
		rows = append(rows, []string{
			j.ID,
			statusText(j.Status),
			jobProgress(j),
			jobName(j),
			ago(j.CreatedAt),
			jobNote(j),
		})
	}
	ui.Table([]string{"ID", "状态", "进度", "名称", "创建", "备注"}, rows)
}

func (c *Client) cmdShutdown(reader *bufio.Reader) {
	fmt.Print("确认关闭服务端? [y/N] ")
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(line), "y") {
		fmt.Println("已取消")
		return
	}
	if err := c.ShutdownServer(); err != nil {
		fmt.Printf("关闭失败: %v\n", err)
		return
	}
	fmt.Println("服务端正在关闭")
	time.Sleep(500 * time.Millisecond)
	os.Exit(0)
}

func jobProgress(j protocol.Job) string {
	switch {
	case j.Status == protocol.JobDone:
		return ui.HumanSize(j.Done)
	case j.Total > 0:
		return fmt.Sprintf("%.1f%% %s/%s",
			float64(j.Done)*100/float64(j.Total), ui.HumanSize(j.Done), ui.HumanSize(j.Total))
	case j.Done > 0:
		return ui.HumanSize(j.Done)
	default:
		return "-"
	}
}

func jobNote(j protocol.Job) string {
	switch {
	case j.RenameErr != "":
		return "改名失败"
	case j.WantName != "" && j.WantName != j.Name:
		return "将改名为 " + j.WantName
	default:
		return ""
	}
}

func jobName(j protocol.Job) string {
	if j.Name != "" {
		return j.Name
	}
	if u := j.URL; u != "" {
		if i := strings.LastIndex(u, "/"); i >= 0 && i+1 < len(u) {
			return u[i+1:]
		}
		return u
	}
	return "-"
}

func ago(ts int64) string {
	if ts <= 0 {
		return "-"
	}
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
}

func printHelp() {
	fmt.Print(`可用命令:
  ls [path]      列出目录（递归，仅显示达到服务端最小大小的文件），结果带序号
  get <序号>     下载上一次 ls 的结果，支持 1-4 / 1-4 7 / all
  wget <url>     提交离线下载：服务端抓取，可改名，可选是否自动传输
  wget           列出全部离线任务
  wget <id>      继续/重试/重新传输某个任务
  shutdown       关闭服务端（需二次确认）
  help           显示本帮助
  quit           退出

示例:
  ls Movies
  get 1-4 7
  wget https://example.com/big.iso

说明:
  - 文件按 basename 保存到 -out 目录，不保留目录层级
  - 中断的下载会留下 <文件名>.kfs-part，重新执行同样的 get 可续传
  - 提示符下停留超过 15 分钟连接会被服务端回收，需要重新启动客户端
  - wget 提交后会询问是否改名、是否在完成后自动传输，直接回车表示默认
`)
}

// stdinAsker 从标准输入读取回答。EOF 视为空回答，保持默认行为。
type stdinAsker struct {
	r *bufio.Reader
}

func (a stdinAsker) Ask(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := a.r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}
