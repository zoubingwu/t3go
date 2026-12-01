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
	c.mu.Lock()
	c.controlID++
	id := fmt.Sprintf("control-%d", c.controlID)
	result := make(chan error, 1)
	c.controls[id] = result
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
	reply := c.controls[id]
	delete(c.controls, id)
	c.mu.Unlock()
	if reply != nil {
		var err error
		if f.Error != nil {
			err = &RequestError{Message: f.Error.Message, Code: f.Error.Code}
		}
		reply <- err
	}
}
