package api

import (
	"encoding/binary"
	"fmt"
	"io"
)

// ExecUpgrade is the Upgrade token for the exec stream. After 101 Switching
// Protocols, client-to-server carries raw terminal input and server-to-client
// carries length-prefixed frames: [1-byte kind][4-byte big-endian length][payload].
const ExecUpgrade = "cradle-exec-v2"

const (
	ExecData byte = 1 // raw terminal output bytes
	ExecExit byte = 2 // 4-byte big-endian int32 exit status
)

const maxExecFrame = 1 << 20

// WriteExecData writes one ExecData frame to w.
func WriteExecData(w io.Writer, data []byte) error {
	var hdr [5]byte
	hdr[0] = ExecData
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(data)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	_, err := w.Write(data)
	return err
}

// WriteExecExit writes an ExecExit frame carrying code to w.
func WriteExecExit(w io.Writer, code int) error {
	var frame [9]byte
	frame[0] = ExecExit
	binary.BigEndian.PutUint32(frame[1:5], 4)
	binary.BigEndian.PutUint32(frame[5:9], uint32(int32(code)))
	_, err := w.Write(frame[:])
	return err
}

// ReadExecFrame reads the next exec frame from r.
// For ExecData, data holds the terminal output bytes.
// For ExecExit, code holds the command's exit status.
func ReadExecFrame(r io.Reader) (kind byte, data []byte, code int, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, 0, err
	}
	kind = hdr[0]
	n := binary.BigEndian.Uint32(hdr[1:])
	switch kind {
	case ExecData:
		if n > maxExecFrame {
			return 0, nil, 0, fmt.Errorf("exec frame too large: %d bytes", n)
		}
		data = make([]byte, n)
		if _, err := io.ReadFull(r, data); err != nil {
			return 0, nil, 0, err
		}
		return ExecData, data, 0, nil
	case ExecExit:
		if n != 4 {
			return 0, nil, 0, fmt.Errorf("bad exec exit frame length: %d", n)
		}
		var b [4]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, nil, 0, err
		}
		return ExecExit, nil, int(int32(binary.BigEndian.Uint32(b[:]))), nil
	default:
		return 0, nil, 0, fmt.Errorf("unknown exec frame type %d", kind)
	}
}
