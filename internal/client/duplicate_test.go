package client

import (
	"reflect"
	"testing"

	"github.com/LiZeC123/kcp-file-sender/internal/protocol"
)

func TestDuplicateBasenames(t *testing.T) {
	entries := []protocol.Entry{
		{Rel: "S01/01.mkv", Size: 1},
		{Rel: "S02/01.mkv", Size: 2},
		{Rel: "S01/02.mkv", Size: 3},
	}
	got := duplicateBasenames(entries)
	want := map[string][]string{
		"01.mkv": {"S01/01.mkv", "S02/01.mkv"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("duplicateBasenames = %v, want %v", got, want)
	}
}

func TestDuplicateBasenamesNone(t *testing.T) {
	entries := []protocol.Entry{
		{Rel: "a/01.mkv"},
		{Rel: "b/02.mkv"},
		{Rel: "03.mkv"},
	}
	if got := duplicateBasenames(entries); len(got) != 0 {
		t.Fatalf("不应有冲突，实际 %v", got)
	}
}
