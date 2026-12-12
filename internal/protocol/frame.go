// Package protocol 定义 kcp-file-sender 的帧格式与消息结构。
//
// 帧格式（8 字节定长头 + 负载）：
//
//	+------+------+---------+------+----------------+
//	| 'K'  | 'F'  | version | type | length (4B BE) | payload
//	+------+------+---------+------+----------------+
//
// 控制帧负载为 UTF-8 JSON，数据帧为裸字节。
package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// Version 是当前协议版本。旧版的隐式字节流不视为协议版本，不做兼容。
	Version = 1

	// HeaderSize 是固定帧头长度。
	HeaderSize = 8

	// MaxFrameSize 是单帧负载上限。
	MaxFrameSize = 2 << 20

	// ProductVersion 是程序版本号。
	ProductVersion = "2.0.0"
)

var (
	ErrBadMagic   = errors.New("帧 magic 不匹配")
	ErrBadVersion = errors.New("协议版本不匹配")
	ErrTooLarge   = errors.New("帧过大")
)

// Type 是帧类型。
type Type uint8

const (
	TypeHello       Type = 0x01
	TypeHelloAck    Type = 0x02
	TypeList        Type = 0x03
	TypeListRes     Type = 0x04
	TypeOpen        Type = 0x05
	TypeOpenRes     Type = 0x06
	TypeData        Type = 0x07
	TypeDataEnd     Type = 0x08
	TypeCancel      Type = 0x09
	TypeJobSubmit   Type = 0x0a
	TypeJobRes      Type = 0x0b
	TypeJobList     Type = 0x0c
	TypeJobListRes  Type = 0x0d
	TypeJobQuery    Type = 0x0e
	TypeBye         Type = 0x0f
	TypeError       Type = 0x10
	TypeShutdown    Type = 0x11
	TypeShutdownAck Type = 0x12
	TypeJobRename   Type = 0x13
)

var typeNames = map[Type]string{
	TypeHello:       "HELLO",
	TypeHelloAck:    "HELLO_ACK",
	TypeList:        "LIST",
	TypeListRes:     "LIST_RES",
	TypeOpen:        "OPEN",
	TypeOpenRes:     "OPEN_RES",
	TypeData:        "DATA",
	TypeDataEnd:     "DATA_END",
	TypeCancel:      "CANCEL",
	TypeJobSubmit:   "JOB_SUBMIT",
	TypeJobRes:      "JOB_RES",
	TypeJobList:     "JOB_LIST",
	TypeJobListRes:  "JOB_LIST_RES",
	TypeJobQuery:    "JOB_QUERY",
	TypeBye:         "BYE",
	TypeError:       "ERROR",
	TypeShutdown:    "SHUTDOWN",
	TypeShutdownAck: "SHUTDOWN_ACK",
	TypeJobRename:   "JOB_RENAME",
}

func (t Type) String() string {
	if s, ok := typeNames[t]; ok {
		return s
	}
	return fmt.Sprintf("UNKNOWN(0x%02x)", uint8(t))
}

// WriteRaw 发送一个负载为裸字节的帧。
func WriteRaw(w io.Writer, t Type, payload []byte) error {
	if len(payload) > MaxFrameSize {
		return fmt.Errorf("%w: %d 字节", ErrTooLarge, len(payload))
	}
	var hdr [HeaderSize]byte
	hdr[0] = 'K'
	hdr[1] = 'F'
	hdr[2] = Version
	hdr[3] = byte(t)
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// WriteJSON 把 v 序列化为 JSON 后发送。
func WriteJSON(w io.Writer, t Type, v any) error {
	if v == nil {
		return WriteRaw(w, t, nil)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("序列化 %s 失败: %w", t, err)
	}
	return WriteRaw(w, t, b)
}

// ReadFrame 读取一个完整帧。
func ReadFrame(r io.Reader) (Type, []byte, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	if hdr[0] != 'K' || hdr[1] != 'F' {
		return 0, nil, ErrBadMagic
	}
	t := Type(hdr[3])
	if hdr[2] != Version {
		return t, nil, fmt.Errorf("%w: 服务端/客户端 v%d，本端 v%d", ErrBadVersion, hdr[2], Version)
	}
	n := binary.BigEndian.Uint32(hdr[4:])
	if n > MaxFrameSize {
		return t, nil, fmt.Errorf("%w: %d 字节", ErrTooLarge, n)
	}
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return t, nil, err
		}
	}
	return t, payload, nil
}

// Decode 把帧负载解析为 T。
func Decode[T any](payload []byte) (T, error) {
	var v T
	if len(payload) == 0 {
		return v, nil
	}
	err := json.Unmarshal(payload, &v)
	return v, err
}

// ---------------- 消息结构 ----------------

type Hello struct {
	Ver    int    `json:"ver"`
	Client string `json:"client"`
}

type HelloAck struct {
	Ver    int    `json:"ver"`
	Server string `json:"server"`
}

type ListReq struct {
	Path string `json:"path"`
}

type Entry struct {
	Rel  string `json:"rel"`
	Size int64  `json:"size"`
}

type ListRes struct {
	Dirs      []string `json:"dirs"`
	Files     []Entry  `json:"files"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
}

type OpenReq struct {
	Rel    string `json:"rel"`
	Offset int64  `json:"offset"`
	Verify bool   `json:"verify"`
}

type OpenRes struct {
	Rel   string `json:"rel"`
	Size  int64  `json:"size"`
	Chunk int    `json:"chunk"`
}

type DataEnd struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256,omitempty"`
}

type JobSubmitReq struct {
	URL string `json:"url"`
}

// Job 是离线下载任务对外暴露的视图。
type Job struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Name   string `json:"name"`
	Rel    string `json:"rel"`
	Status string `json:"status"`
	Done   int64  `json:"done"`
	Total  int64  `json:"total"`
	SHA256 string `json:"sha256,omitempty"`
	Err    string `json:"err,omitempty"`
	// WantName 是用户指定的目标文件名；为空表示沿用推导出的名字。
	WantName string `json:"want_name,omitempty"`
	// RenameErr 非空表示改名失败，文件仍保留在 Name/Rel 指向的位置。
	RenameErr  string `json:"rename_err,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
}

// 任务状态。
const (
	JobQueued  = "queued"
	JobRunning = "running"
	JobDone    = "done"
	JobFailed  = "failed"
)

type JobRes struct {
	Job Job `json:"job"`
}

type JobListRes struct {
	Jobs []Job `json:"jobs"`
}

type JobQueryReq struct {
	ID    string `json:"id"`
	Retry bool   `json:"retry"`
}

type JobRenameReq struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ShutdownAck struct {
	OK bool `json:"ok"`
}

// Error 是服务端返回给客户端的错误。
type Error struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
}

func (e Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Msg)
}

// 错误码。
const (
	CodeBadRequest       = "bad_request"
	CodeProtocolMismatch = "protocol_mismatch"
	CodeForbiddenPath    = "forbidden_path"
	CodeNotFound         = "not_found"
	CodeNotRegular       = "not_regular"
	CodeOffsetInvalid    = "offset_invalid"
	CodeTooLarge         = "too_large"
	CodeJobLimit         = "job_limit"
	CodeJobNotFound      = "job_not_found"
	CodeURLBlocked       = "url_blocked"
	CodeNameConflict     = "name_conflict"
	CodeBusy             = "busy"
	CodeInternal         = "internal"
)
