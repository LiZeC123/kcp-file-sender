package vault

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newTestVault(t *testing.T) (*Vault, string) {
	t.Helper()
	root := t.TempDir()
	v, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return v, root
}

func TestJoinRejects(t *testing.T) {
	v, _ := newTestVault(t)

	cases := []struct {
		name string
		rel  string
	}{
		{"父目录", "../etc/passwd"},
		{"嵌套父目录", "a/../../b"},
		{"绝对路径", "/etc/passwd"},
		{"反斜杠绝对路径", `\etc\passwd`},
		{"盘符", `C:\Windows\win.ini`},
		{"UNC", `\\server\share\x`},
		{"NUL 字符", "a\x00b"},
		{"未完成文件", "x.kfs-part"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := v.Join(c.rel); !errors.Is(err, ErrPath) {
				t.Fatalf("Join(%q) 期望 ErrPath，实际 %v", c.rel, err)
			}
		})
	}
}

func TestJoinAccepts(t *testing.T) {
	v, root := newTestVault(t)
	for _, rel := range []string{"", ".", "a.txt", "a/b/c.bin", "中文/文件.mkv"} {
		abs, err := v.Join(rel)
		if err != nil {
			t.Fatalf("Join(%q): %v", rel, err)
		}
		if abs != root && !isUnder(root, abs) {
			t.Fatalf("Join(%q) = %q，不在根目录 %q 下", rel, abs, root)
		}
	}
}

func TestResolveRejectsSymlinkEscape(t *testing.T) {
	v, root := newTestVault(t)

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("无法创建软链: %v", err)
	}

	if _, err := v.Resolve("link/secret"); !errors.Is(err, ErrPath) {
		t.Fatalf("期望 ErrPath，实际 %v", err)
	}
}

func TestOpenRejectsDirectoryAndMissing(t *testing.T) {
	v, root := newTestVault(t)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, _, err := v.Open("dir"); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("目录期望 ErrNotRegular，实际 %v", err)
	}
	if _, _, err := v.Open("nope.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在期望 ErrNotFound，实际 %v", err)
	}
}

func TestOpenRegularFile(t *testing.T) {
	v, root := newTestVault(t)
	want := []byte("hello")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), want, 0o644); err != nil {
		t.Fatal(err)
	}

	f, fi, err := v.Open("a.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	if fi.Size() != int64(len(want)) {
		t.Fatalf("size = %d, want %d", fi.Size(), len(want))
	}
}

func isUnder(root, p string) bool {
	return len(p) > len(root) && p[:len(root)+1] == root+string(os.PathSeparator)
}
