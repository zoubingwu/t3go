// Package workflows loads user-authored JavaScript modules with the pinned T3 scripting API.
package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"t3go/internal/extras"
)

type Problem struct {
	Message string `json:"message"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
}

type Summary struct {
	Name     string   `json:"name"`
	Version  float64  `json:"version"`
	Triggers []string `json:"triggers"`
	Asks     []struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	} `json:"asks,omitempty"`
}

type Trigger struct {
	Kind     string    `json:"kind"`
	Project  string    `json:"project"`
	Labels   []any     `json:"labels"`
	Query    *string   `json:"query"`
	ID       string    `json:"id"`
	Schedule *Schedule `json:"schedule"`
}

type Schedule struct {
	Type      string  `json:"type"`
	EveryMS   float64 `json:"everyMs"`
	TimeOfDay string  `json:"timeOfDay"`
	Weekdays  []int   `json:"weekdays"`
}

type Definition struct {
	Triggers    []Trigger  `json:"triggers"`
	HasCleanup  bool       `json:"hasCleanup"`
	Module      *Module    `json:"-"`
	Summary     Summary    `json:"summary"`
	Tag         string     `json:"tag"`
	ResumeAfter []*float64 `json:"resumeAfter"`
}

type Result struct {
	Definitions []Definition `json:"definitions"`
	Problem     *Problem     `json:"problem"`
}

func Evaluate(ctx context.Context, file, name string, generation int) Result {
	failure := func(err error) Result { return Result{Problem: &Problem{Message: err.Error(), File: name}} }
	if extras.WorkflowLoader == "" {
		return failure(errors.New("workflow scripting requires a t3go extras build"))
	}
	out, err := os.CreateTemp("", "t3go-workflow-*")
	if err != nil {
		return failure(err)
	}
	defer os.Remove(out.Name())
	if err := out.Close(); err != nil {
		return failure(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-", file, name, out.Name(), strconv.Itoa(generation))
	cmd.Stdin = strings.NewReader(extras.WorkflowLoader)
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return failure(errors.New("It did not finish loading within 20 seconds. Something at the top of the file waits for good."))
		}
		return failure(err)
	}
	data, err := os.ReadFile(out.Name())
	if err != nil {
		return failure(err)
	}
	var result Result
	if err = json.Unmarshal(data, &result); err != nil {
		return failure(err)
	}
	return result
}
