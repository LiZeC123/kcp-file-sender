package protocol

import (
	"bytes"
	"errors"
	"testing"
)

func TestFrameRoundTripJSON(t *testing.T) {
	var buf bytes.Buffer
	in := OpenReq{Rel: "a/b.mkv", Offset: 12345, Verify: true}
	if err := WriteJSON(&buf, TypeOpen, in); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}

	typ, payload, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if typ != TypeOpen {
		t.Fatalf("type = %v, want OPEN", typ)
	}
	out, err := Decode[OpenReq](payload)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if out != in {
		t.Fatalf("roundtrip = %+v, want %+v", out, in)
	}
}

func TestFrameRoundTripRaw(t *testing.T) {
	var buf bytes.Buffer
	data := bytes.Repeat([]byte("x"), 1024)
	if err := WriteRaw(&buf, TypeData, data); err != nil {
		t.Fatalf("WriteRaw: %v", err)
	}
	typ, payload, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if typ != TypeData {
		t.Fatalf("type = %v, want DATA", typ)
	}
	if !bytes.Equal(payload, data) {
		t.Fatal("payload 不一致")
	}
}

func TestFrameBadMagic(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{'X', 'Y', Version, 0, 0, 0, 0, 0})
	_, _, err := ReadFrame(&buf)
	if !errors.Is(err, ErrBadMagic) {
		t.Fatalf("期望 ErrBadMagic，实际 %v", err)
	}
}

func TestFrameBadVersion(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{'K', 'F', Version + 1, 0, 0, 0, 0, 0})
	_, _, err := ReadFrame(&buf)
	if !errors.Is(err, ErrBadVersion) {
		t.Fatalf("期望 ErrBadVersion，实际 %v", err)
	}
}

func TestFrameTooLarge(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{'K', 'F', Version, 0, 0, 0x40, 0x00, 0x00})
	_, _, err := ReadFrame(&buf)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("期望 ErrTooLarge，实际 %v", err)
	}
}

func TestFrameTruncated(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{'K', 'F', Version, 0})
	if _, _, err := ReadFrame(&buf); err == nil {
		t.Fatal("截断帧应当报错")
	}
}

func FuzzReadFrame(f *testing.F) {
	f.Add([]byte{'K', 'F', Version, byte(TypeHello), 0, 0, 0, 2, '{', '}'})
	f.Add([]byte{'K', 'F', Version, byte(TypeData), 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = ReadFrame(bytes.NewReader(data))
	})
}
