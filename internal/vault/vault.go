// Package vault 提供单根 jail 的路径校验与安全打开。
//
// 只做「基本校验」：拒绝 ..、绝对路径、盘符、软链逃逸、非普通文件、未完成的
// .kfs-part。不按「存在恶意客户端」设计，因此不做逐段 Lstat、不做 openat/TOCTOU 防护。
package vault

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// PartSuffix 是未完成下载的临时后缀。
const PartSuffix = ".kfs-part"

var (
	ErrPath       = errors.New("路径非法")
	ErrNotFound   = errors.New("文件不存在")
	ErrNotRegular = errors.New("不是普通文件")
)

// Vault 表示一个已规范化的根目录。
type Vault struct {
	root string // 已 EvalSymlinks 的绝对路径
}

// New 校验并规范化根目录。
func New(root string) (*Vault, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("根目录无效: %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("根目录不存在: %w", err)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("根目录不是目录: %s", real)
	}
	return &Vault{root: real}, nil
}

// Root 返回规范化后的根目录。
func (v *Vault) Root() string { return v.root }

// Join 只做字符串层面的校验与拼接，不访问文件系统。
func (v *Vault) Join(rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("%w: 含 NUL 字符", ErrPath)
	}
	if len(rel) > 4096 {
		return "", fmt.Errorf("%w: 路径过长", ErrPath)
	}

	// 反斜杠统一当分隔符处理，避免 Windows 客户端/文件名绕过。
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("%w: 绝对路径", ErrPath)
	}
	if isDrivePath(rel) {
		return "", fmt.Errorf("%w: 盘符路径", ErrPath)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: 含 .. 段", ErrPath)
		}
	}
	clean := path.Clean(rel)
	if clean == "." || clean == "/" {
		return v.root, nil
	}
	if strings.HasSuffix(clean, PartSuffix) {
		return "", fmt.Errorf("%w: 未完成文件", ErrPath)
	}

	abs := filepath.Join(v.root, filepath.FromSlash(clean))
	if !v.inside(abs) {
		return "", fmt.Errorf("%w: 越出根目录", ErrPath)
	}
	return abs, nil
}

// Resolve 在 Join 的基础上解析软链并复核前缀，返回真实绝对路径。
func (v *Vault) Resolve(rel string) (string, error) {
	abs, err := v.Join(rel)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, rel)
		}
		return "", err
	}
	if !v.inside(real) {
		return "", fmt.Errorf("%w: 软链指向根目录之外", ErrPath)
	}
	return real, nil
}

// Open 打开一个位于根目录内的普通文件。
func (v *Vault) Open(rel string) (*os.File, os.FileInfo, error) {
	abs, err := v.Resolve(rel)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: %s", ErrNotFound, rel)
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}
	return f, fi, nil
}

// Rel 把根内的绝对路径转换成斜杠分隔的相对路径。
func (v *Vault) Rel(abs string) (string, error) {
	r, err := filepath.Rel(v.root, abs)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(r), nil
}

func (v *Vault) inside(p string) bool {
	return p == v.root || strings.HasPrefix(p, v.root+string(os.PathSeparator))
}

func isDrivePath(s string) bool {
	if len(s) < 2 {
		return false
	}
	c := s[0]
	if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
		return false
	}
	return s[1] == ':'
}
