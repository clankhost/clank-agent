// Package dockertest helps tests stand in for the Docker Engine.
package dockertest

import (
	"encoding/binary"

	"github.com/moby/moby/api/pkg/stdcopy"
)

// Frame wraps payload the way the engine multiplexes output of a container
// without a TTY: an 8-byte header with the stream and length, then the bytes.
func Frame(stream stdcopy.StdType, payload []byte) []byte {
	header := make([]byte, 8, 8+len(payload))
	header[0] = byte(stream)
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}
