package ui

import (
	"reflect"
	"testing"
)

func TestParseSelectionValid(t *testing.T) {
	cases := []struct {
		line  string
		total int
		want  []uint32
	}{
		{"1", 5, []uint32{0}},
		{"5", 5, []uint32{4}},
		{"1-4", 5, []uint32{0, 1, 2, 3}},
		{"1-4 7", 10, []uint32{0, 1, 2, 3, 6}},
		{"all", 3, []uint32{0, 1, 2}},
		{"3 3 3", 5, []uint32{2}},
		{"  2  ", 5, []uint32{1}},
	}
	for _, c := range cases {
		got, err := ParseSelection(c.line, c.total)
		if err != nil {
			t.Fatalf("ParseSelection(%q): %v", c.line, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("ParseSelection(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestParseSelectionInvalid(t *testing.T) {
	cases := []struct {
		line  string
		total int
	}{
		{"", 5},
		{"0", 5},
		{"6", 5},
		{"4-1", 5},
		{"1 - 4", 5},
		{"all 1", 5},
		{"1-2-3", 5},
		{"abc", 5},
		{"1-", 5},
		{"-4", 5},
		{"-", 5},
	}
	for _, c := range cases {
		if _, err := ParseSelection(c.line, c.total); err == nil {
			t.Fatalf("ParseSelection(%q) 应当报错", c.line)
		}
	}
}

func TestHumanSize(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{512, "512 B"},
		{1024, "1.00 KiB"},
		{1024 * 1024, "1.00 MiB"},
		{3 * 1024 * 1024 * 1024, "3.00 GiB"},
	}
	for _, c := range cases {
		if got := HumanSize(c.in); got != c.want {
			t.Fatalf("HumanSize(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}
