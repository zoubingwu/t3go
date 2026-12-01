package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"strings"
	"time"
)

type peerStreamReader struct{ peerReadResponse }

func (r peerStreamReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(75*time.Second, r.cancel)
	defer timer.Stop()
	return r.response.Body.Read(p)
}

// SSE permits CR, LF and CRLF line endings.
func splitPeerEventLine(data []byte, eof bool) (int, []byte, error) {
	index := bytes.IndexAny(data, "\r\n")
	if index < 0 {
		if eof && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	}
	end := index + 1
	if data[index] == '\r' {
		if end == len(data) && !eof {
			return 0, nil, nil
		}
		if end < len(data) && data[end] == '\n' {
			end++
		}
	}
	return end, data[:index], nil
}

func (c *socket) streamPeerThread(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	err := c.withPeerThread(ctx, f.Payload, "stream", "", func(r peerReadResponse) error {
		lines := bufio.NewScanner(peerStreamReader{r})
		lines.Split(splitPeerEventLine)
		lines.Buffer(make([]byte, 4096), math.MaxInt)
		var data strings.Builder
		first := true
		var window chunkWindow
		root := storageContracts.Roots["OrchestrationV2ThreadStreamItem"]
		for lines.Scan() {
			line := lines.Text()
			if first {
				line = strings.TrimPrefix(line, "\ufeff")
				first = false
			}
			if line != "" {
				field, value, _ := strings.Cut(line, ":")
				if field == "data" {
					data.WriteString(strings.TrimPrefix(value, " "))
					data.WriteByte('\n')
				}
				continue
			}
			if data.Len() == 0 {
				continue
			}
			var raw object
			err := json.Unmarshal([]byte(data.String()), &raw)
			data.Reset()
			if err != nil {
				continue
			}
			decoded, ok := decodeStoredShape(root, raw, "")
			item := asObject(decoded)
			if !ok || item["kind"] == "unknown-event" {
				continue
			}
			if !window.acquire(ctx, acks) {
				return ctx.Err()
			}
			if err := c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{item}}); err != nil {
				return err
			}
		}
		if err := lines.Err(); err != nil && err != io.EOF && r.response.Request.Context().Err() == nil {
			return r.unreachable(namedCause("HttpClientError", "Decode error (200 GET "+r.response.Request.URL.String()+")", nil))
		}
		return r.unreachable(nil)
	})
	if err != nil && ctx.Err() == nil {
		c.failError(f.ID, err)
	}
}
