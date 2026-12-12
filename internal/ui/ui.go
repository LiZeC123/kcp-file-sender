// Package ui 提供终端输出：大小/时长格式化、选择语法解析、进度条。
package ui

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// HumanSize 把字节数格式化为人性化字符串（保留 2 位小数）。
func HumanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	return fmt.Sprintf("%.2f %s", float64(n)/float64(div), units[exp+1])
}

// FormatDuration 把秒数格式化为 mm:ss 或 h:mm:ss。
func FormatDuration(sec float64) string {
	if sec < 0 || sec != sec { // 负值或 NaN
		return "--:--"
	}
	total := int(sec)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

// IsTTY 判断 stdout 是否是终端。
func IsTTY() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// ParseSelection 解析用户选择，返回从 0 开始的序号列表（保持首次出现顺序，自动去重）。
//
// 支持：
//   - 单个序号，如 "3"
//   - 闭区间范围，如 "1-4"
//   - "all"（表示全部），且不能与其他 token 混用
//
// 严格模式：反向范围 / 范围带空格 / 越界 / all 混用 / 非法 token 均返回错误。
func ParseSelection(line string, total int) ([]uint32, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil, fmt.Errorf("未选择任何文件")
	}

	if strings.EqualFold(trimmed, "all") {
		seqs := make([]uint32, total)
		for i := 0; i < total; i++ {
			seqs[i] = uint32(i)
		}
		return seqs, nil
	}

	parts := strings.Fields(trimmed)
	if len(parts) == 0 {
		return nil, fmt.Errorf("未选择任何文件")
	}

	var seqs []uint32
	seen := make(map[int]bool)
	appendOne := func(n int) error {
		if n < 1 || n > total {
			return fmt.Errorf("序号越界: %d (有效范围 1-%d)", n, total)
		}
		if seen[n] {
			return nil
		}
		seen[n] = true
		seqs = append(seqs, uint32(n-1))
		return nil
	}

	for _, p := range parts {
		if strings.EqualFold(p, "all") {
			return nil, fmt.Errorf("all 不能与其他序号混用")
		}

		if strings.Contains(p, "-") {
			// 注意: "1 - 4" 会被 Fields 拆成 "1" "-" "4"，走到这里时 p="-"，下面的空判断会捕获它。
			pair := strings.SplitN(p, "-", 2)
			if len(pair) != 2 {
				return nil, fmt.Errorf("非法范围: %s", p)
			}
			a, b := pair[0], pair[1]
			if a == "" || b == "" {
				return nil, fmt.Errorf("非法范围: %s", p)
			}
			if strings.Contains(b, "-") {
				return nil, fmt.Errorf("非法范围: %s", p)
			}
			start, err := strconv.Atoi(a)
			if err != nil {
				return nil, fmt.Errorf("非法范围起点: %s", a)
			}
			end, err := strconv.Atoi(b)
			if err != nil {
				return nil, fmt.Errorf("非法范围终点: %s", b)
			}
			if start > end {
				return nil, fmt.Errorf("非法范围 (起点大于终点): %s", p)
			}
			for i := start; i <= end; i++ {
				if err := appendOne(i); err != nil {
					return nil, err
				}
			}
		} else {
			n, err := strconv.Atoi(p)
			if err != nil {
				return nil, fmt.Errorf("非法序号: %s", p)
			}
			if err := appendOne(n); err != nil {
				return nil, err
			}
		}
	}

	if len(seqs) == 0 {
		return nil, fmt.Errorf("未选择任何文件")
	}
	return seqs, nil
}

const barWidth = 30

// Progress 是单行进度条。TTY 下用 \r 原地刷新，非 TTY 下每 5 秒输出一行。
type Progress struct {
	label     string
	total     int64
	start     time.Time
	lastPaint time.Time
	tty       bool
	painted   bool
}

// NewProgress 创建进度条。total <= 0 表示总大小未知。
func NewProgress(label string, total int64) *Progress {
	return &Progress{
		label: label,
		total: total,
		start: time.Now(),
		tty:   IsTTY(),
	}
}

// Update 在必要时刷新进度。
func (p *Progress) Update(done int64) {
	interval := time.Second
	if !p.tty {
		interval = 5 * time.Second
	}
	if time.Since(p.lastPaint) < interval {
		return
	}
	p.lastPaint = time.Now()
	p.render(done)
}

// Finish 输出最终状态并换行。
func (p *Progress) Finish(done int64) {
	p.render(done)
	if p.tty {
		fmt.Println()
	}
}

func (p *Progress) render(done int64) {
	elapsed := time.Since(p.start).Seconds()
	var rate float64
	if elapsed > 0 {
		rate = float64(done) / elapsed / 1024 / 1024
	}

	name := p.label
	if len(name) > 40 {
		name = "..." + name[len(name)-37:]
	}

	if p.total <= 0 {
		line := fmt.Sprintf("%-40s %10s  %6.2f MiB/s  ELP %s",
			name, HumanSize(done), rate, FormatDuration(elapsed))
		p.paint(line)
		return
	}

	frac := float64(done) / float64(p.total)
	if frac > 1 {
		frac = 1
	}
	if frac < 0 {
		frac = 0
	}
	finished := done >= p.total
	pct := frac * 100
	if finished {
		pct = 100
	}

	filled := int(frac * barWidth)
	if finished {
		filled = barWidth
	}
	bar := strings.Repeat("=", filled)
	if filled < barWidth {
		bar += ">" + strings.Repeat(" ", barWidth-filled-1)
	}

	var eta string
	switch {
	case finished:
		eta = "00:00"
	case rate > 0:
		eta = FormatDuration(float64(p.total-done) / (rate * 1024 * 1024))
	default:
		eta = "--:--"
	}

	line := fmt.Sprintf("%-40s [%s] %5.1f%%  %6.2f MiB/s ELP %s ETA %s",
		name, bar, pct, rate, FormatDuration(elapsed), eta)
	p.paint(line)
}

func (p *Progress) paint(line string) {
	if p.tty {
		fmt.Printf("\r%s", line)
	} else {
		if !p.painted || time.Since(p.lastPaint) >= 5*time.Second {
			fmt.Println(line)
		}
	}
	p.painted = true
}

// Table 按列打印一个简单的左对齐表格。
func Table(headers []string, rows [][]string) {
	if len(rows) == 0 {
		return
	}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = displayWidth(h)
	}
	for _, r := range rows {
		for i, c := range r {
			if i < len(widths) && displayWidth(c) > widths[i] {
				widths[i] = displayWidth(c)
			}
		}
	}
	printRow := func(cells []string) {
		var b strings.Builder
		for i, c := range cells {
			b.WriteString(c)
			if i < len(cells)-1 {
				pad := widths[i] - displayWidth(c) + 2
				b.WriteString(strings.Repeat(" ", pad))
			}
		}
		fmt.Println(b.String())
	}
	printRow(headers)
	for _, r := range rows {
		printRow(r)
	}
}

// displayWidth 粗略估算显示宽度：CJK 字符按 2 列计。
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f || r >= 0x2e80 && r <= 0xa4cf ||
			r >= 0xac00 && r <= 0xd7a3 || r >= 0xf900 && r <= 0xfaff ||
			r >= 0xfe30 && r <= 0xfe6f || r >= 0xff00 && r <= 0xff60 ||
			r >= 0xffe0 && r <= 0xffe6) {
			w += 2
		} else {
			w++
		}
	}
	return w
}
