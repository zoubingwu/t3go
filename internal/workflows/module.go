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

	"t3go/internal/extras"
)

type Module struct {
	mu      sync.Mutex
	writes  sync.Mutex
	input   io.WriteCloser
	stop    context.CancelFunc
	done    chan struct{}
	next    uint64
	pending map[uint64]*moduleCall
	refs    int
}

type moduleCall struct {
	replies chan moduleReply
	done    <-chan struct{}
}

// Operation is a scripting API request within one execution.
type Operation struct {
	Transaction uint64          `json:"transaction"`
	Method      string          `json:"method"`
	Name        string          `json:"name"`
	Attempt     int             `json:"attempt"`
	Value       json.RawMessage `json:"value"`
}

type Handler func(context.Context, Operation) (any, error)

type moduleReply struct {
	Callback  uint64          `json:"callback"`
	Operation Operation       `json:"operation"`
	ID        uint64          `json:"id"`
	Result    json.RawMessage `json:"result"`
	Error     *string         `json:"error"`
}

func Load(ctx context.Context, path, name string, generation int) (Result, *Module) {
	failure := func(err error) (Result, *Module) {
		return Result{Problem: &Problem{Message: err.Error(), File: name}}, nil
	}
	if extras.WorkflowLoader == "" {
		return failure(errors.New("workflow scripting requires a t3go extras build"))
	}
	script, err := os.CreateTemp("", "t3go-workflow-*.mjs")
	if err != nil {
		return failure(err)
	}
	defer os.Remove(script.Name())
	_, err = script.WriteString(extras.WorkflowLoader)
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
	m := &Module{input: in, stop: stop, done: make(chan struct{}), pending: map[uint64]*moduleCall{0: {replies: ready, done: life.Done()}}, refs: 1}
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
			call := m.pending[r.ID]
			m.mu.Unlock()
			if call != nil {
				select {
				case call.replies <- r:
				case <-call.done:
				case <-life.Done():
				}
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

func (m *Module) Call(ctx context.Context, request any, result any, handle Handler, interrupt <-chan struct{}) error {
	m.mu.Lock()
	m.next++
	id := m.next
	ch := make(chan moduleReply, 1)
	done := make(chan struct{})
	m.pending[id] = &moduleCall{ch, done}
	m.mu.Unlock()
	defer func() { close(done); m.mu.Lock(); delete(m.pending, id); m.mu.Unlock() }()
	if err := m.send(map[string]any{"id": id, "request": request}); err != nil {
		return err
	}
	ops, cancel := context.WithCancel(ctx)
	var pending sync.WaitGroup
	fault := make(chan error, 1)
	defer pending.Wait()
	defer cancel()
	for {
		select {
		case r := <-ch:
			if r.Callback != 0 {
				pending.Go(func() {
					reply := map[string]any{"callback": r.Callback}
					if handle == nil {
						reply["error"] = "Unexpected operation outside a workflow run."
					} else if value, err := handle(ops, r.Operation); err != nil {
						reply["error"] = err.Error()
					} else {
						reply["result"] = value
					}
					if err := m.send(reply); err != nil {
						select {
						case fault <- err:
						default:
						}
					}
				})
				continue
			}
			if r.Error != nil {
				return errors.New(*r.Error)
			}
			return json.Unmarshal(r.Result, result)
		case <-interrupt:
			interrupt = nil
			if err := m.send(map[string]any{"id": id, "interrupt": true}); err != nil {
				return err
			}
		case err := <-fault:
			return err
		case <-m.done:
			return errors.New("The workflow module exited during execution.")
		case <-ctx.Done():
			_ = m.send(map[string]any{"id": id, "cancel": true})
			return ctx.Err()
		}
	}
}
