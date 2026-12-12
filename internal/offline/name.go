package offline

import (
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

const maxNameBytes = 200

// deriveName 按 Content-Disposition → URL basename → 兜底的顺序推导文件名。
func deriveName(resp *http.Response, u *url.URL) string {
	fallback := fallbackName()

	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := strings.TrimSpace(params["filename"]); fn != "" {
				return sanitizeName(fn, fallback)
			}
		}
	}
	if b := path.Base(u.Path); b != "" && b != "/" && b != "." {
		if decoded, err := url.PathUnescape(b); err == nil {
			b = decoded
		}
		return sanitizeName(b, fallback)
	}
	return fallback
}

func fallbackName() string {
	return fmt.Sprintf("download-%d.bin", time.Now().Unix())
}

// sanitizeName 只保留最后一段，去掉控制字符与文件系统非法字符。
func sanitizeName(name, fallback string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}

	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			// 丢掉控制字符
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}

	name = strings.TrimSpace(b.String())
	name = strings.Trim(name, ".")
	if name == "" || name == "." || name == ".." {
		return fallback
	}
	return truncateName(name, maxNameBytes)
}

func truncateName(name string, max int) string {
	if len(name) <= max {
		return name
	}
	ext := path.Ext(name)
	if len(ext) > 20 {
		ext = ""
	}
	keep := max - len(ext)
	for keep > 0 && !utf8.RuneStart(name[keep]) {
		keep--
	}
	if keep <= 0 {
		return name[:0] + ext
	}
	return name[:keep] + ext
}
