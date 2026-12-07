package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// RequestError is a negative JSON-RPC reply from the running app-server.
type RequestError struct {
	Message string
	Code    int
}

func (e *RequestError) Error() string { return e.Message }

// Control sends a request while the turn loop continues reading notifications.
func (c *Client) Control(ctx context.Context, method string, params Object) error {
	return c.ControlWithAck(ctx, method, params, nil)
}

type controlRequest struct {
	result chan error
	onAck  func()
}

// ControlWithAck applies a successful acknowledgement in wire order, before
// the reader handles a following turn/completed notification.
func (c *Client) ControlWithAck(ctx context.Context, method string, params Object, onAck func()) error {
	c.mu.Lock()
	c.controlID++
	id := fmt.Sprintf("control-%d", c.controlID)
	result := make(chan error, 1)
	c.controls[id] = controlRequest{result: result, onAck: onAck}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.controls, id); c.mu.Unlock() }()
	if err := c.send(Object{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return errors.New("Codex session ended")
	}
}

func (c *Client) controlReply(f Frame) {
	var id string
	if json.Unmarshal(f.ID, &id) != nil {
		return
	}
	c.mu.Lock()
	reply, ok := c.controls[id]
	delete(c.controls, id)
	c.mu.Unlock()
	if ok {
		var err error
		if f.Error != nil {
			err = &RequestError{Message: f.Error.Message, Code: f.Error.Code}
		} else if reply.onAck != nil {
			reply.onAck()
		}
		reply.result <- err
	}
}
