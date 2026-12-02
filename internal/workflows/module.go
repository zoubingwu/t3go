// A loaded module keeps its closures across requests and across rejected edits.
package workflows

import (
	"context"
	"encoding/json"
	"errors"

	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

type Module struct {
	mu      sync.Mutex
	writes  sync.Mutex
	input   io.WriteCloser
	stop    context.CancelFunc
	done    chan struct{}
	next    uint64
	pending map[uint64]chan moduleReply
	refs    int
}

type moduleReply struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *string         `json:"error"`
}

func Load(ctx context.Context, path, name string, generation int) (Result, *Module) {
	failure := func(err error) (Result, *Module) {
		return Result{Problem: &Problem{Message: err.Error(), File: name}}, nil
	}
	script, err := os.CreateTemp("", "t3go-workflow-*.mjs")
	if err != nil {
		return failure(err)
	}
	defer os.Remove(script.Name())
	_, err = script.WriteString(loader)
	closed := script.Close()
	if err != nil {
		return failure(err)
	}
	if closed != nil {
		return failure(closed)
	}
	life, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(life, "node", script.Name(), path, name, "--serve", strconv.Itoa(generation))
	in, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return failure(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		in.Close()
		return failure(err)
	}
	ready := make(chan moduleReply, 1)
	m := &Module{input: in, stop: stop, done: make(chan struct{}), pending: map[uint64]chan moduleReply{0: ready}, refs: 1}
	if err = cmd.Start(); err != nil {
		stop()
		in.Close()
		out.Close()
		return failure(err)
	}
	go func() {
		defer close(m.done)
		decoder := json.NewDecoder(out)
		for {
			var r moduleReply
			if decoder.Decode(&r) != nil {
				break
			}
			m.mu.Lock()
			ch := m.pending[r.ID]
			m.mu.Unlock()
			if ch != nil {
				ch <- r
			}
		}
		stop()
		in.Close()
		cmd.Wait()
	}()
	select {
	case r := <-ready:
		var result Result
		if err := json.Unmarshal(r.Result, &result); err != nil {
			stop()
			return failure(err)
		}
		if result.Problem != nil || len(result.Definitions) == 0 {
			stop()
			return result, nil
		}
		for i := range result.Definitions {
			result.Definitions[i].Module = m
		}
		return result, m
	case <-m.done:
		return failure(errors.New("The workflow module exited while loading."))
	case <-ctx.Done():
		stop()
		return failure(ctx.Err())
	case <-time.After(20 * time.Second):
		stop()
		return failure(errors.New("It did not finish loading within 20 seconds. Something at the top of the file waits for good."))
	}
}

func (m *Module) Retain() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refs == 0 {
		return false
	}
	m.refs++
	return true
}

func (m *Module) Release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refs--
	if m.refs == 0 {
		m.stop()
	}
}

func (m *Module) send(v any) error {
	m.writes.Lock()
	defer m.writes.Unlock()
	return json.NewEncoder(m.input).Encode(v)
}

func (m *Module) Call(ctx context.Context, request any, result any) error {
	m.mu.Lock()
	m.next++
	id := m.next
	ch := make(chan moduleReply, 1)
	m.pending[id] = ch
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.pending, id); m.mu.Unlock() }()
	if err := m.send(map[string]any{"id": id, "request": request}); err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return errors.New(*r.Error)
		}
		return json.Unmarshal(r.Result, result)
	case <-m.done:
		return errors.New("The workflow module exited during execution.")
	case <-ctx.Done():
		_ = m.send(map[string]any{"id": id, "cancel": true})
		return ctx.Err()
	}
}
