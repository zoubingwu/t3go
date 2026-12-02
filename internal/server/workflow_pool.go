package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
)

type workflowPlace struct {
	seq                    int64
	run, name, pool, state string
	size                   float64
	paused                 bool
}

type poolLoad struct {
	count int
	limit float64
}
type poolLoads map[string]poolLoad

func (p poolLoads) add(pool string, n int, limit float64) {
	value, present := p[pool]
	value.count += n
	if !present || limit < value.limit {
		value.limit = limit
	}
	p[pool] = value
}
func (p poolLoads) fits(pool string, want poolLoad) bool {
	held, ok := p[pool]
	limit := want.limit
	if ok {
		limit = min(limit, held.limit)
	}
	return float64(held.count+want.count) <= limit
}

// Resuming owners reacquire all their old places together. Within each pool an
// earlier request that does not fit prevents smaller requests from overtaking it.
func availableWorkflowPlaces(places []workflowPlace) []workflowPlace {
	held := poolLoads{}
	var order []string
	returning := map[string][]workflowPlace{}
	for _, p := range places {
		switch p.state {
		case "held":
			held.add(p.pool, 1, p.size)
		case "returning":
			if !p.paused {
				if _, ok := returning[p.run]; !ok {
					order = append(order, p.run)
				}
				returning[p.run] = append(returning[p.run], p)
			}
		}
	}
	closed := map[string]bool{}
	var grants []workflowPlace
	for _, run := range order {
		group := returning[run]
		wants := poolLoads{}
		for _, p := range group {
			wants.add(p.pool, 1, p.size)
		}
		ready := true
		for pool, want := range wants {
			if !held.fits(pool, want) {
				closed[pool] = true
			}
			if closed[pool] {
				ready = false
			}
		}
		if ready {
			for pool, want := range wants {
				held.add(pool, want.count, want.limit)
			}
			grants = append(grants, group...)
			delete(returning, run)
		}
	}
	for _, p := range places {
		if p.state != "queued" || p.paused || closed[p.pool] || returning[p.run] != nil {
			continue
		}
		if !held.fits(p.pool, poolLoad{1, p.size}) {
			closed[p.pool] = true
			continue
		}
		held.add(p.pool, 1, p.size)
		grants = append(grants, p)
	}
	return grants
}

func readWorkflowPlaces(ctx context.Context, tx *sql.Tx) ([]workflowPlace, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.seq,p.run_id,p.name,p.pool,p.state,p.size,r.status='paused'
 FROM workflow_pool_places p JOIN workflow_runs r USING(run_id) WHERE p.state!='away' AND r.ended_at IS NULL ORDER BY p.seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var places []workflowPlace
	for rows.Next() {
		var p workflowPlace
		if err := rows.Scan(&p.seq, &p.run, &p.name, &p.pool, &p.state, &p.size, &p.paused); err != nil {
			return nil, err
		}
		places = append(places, p)
	}
	return places, rows.Err()
}

func (s *Server) commitWorkflowPlaces(ctx context.Context, tx *sql.Tx) error {
	places, err := readWorkflowPlaces(ctx, tx)
	if err != nil {
		return err
	}
	resumed := map[string]bool{}
	for _, p := range availableWorkflowPlaces(places) {
		if _, err = tx.ExecContext(ctx, "UPDATE workflow_pool_places SET state='held' WHERE seq=?", p.seq); err != nil {
			return err
		}
		if p.state == "returning" {
			resumed[p.run] = true
		}
	}
	at := now()
	for run := range resumed {
		if _, err = tx.ExecContext(ctx, workflowResumeStatus, run, at, run); err != nil {
			return err
		}
	}
	// This also finishes a grant that the release persisted just before a restart.
	rows, err := tx.QueryContext(ctx, `SELECT p.run_id,p.name FROM workflow_pool_places p JOIN workflow_waits w USING(run_id,name)
 WHERE p.state='held' AND w.signalled_at IS NULL ORDER BY p.seq`)
	if err != nil {
		return err
	}
	var pending [][2]string
	for rows.Next() {
		var p [2]string
		if err = rows.Scan(&p[0], &p[1]); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, p := range pending {
		if _, err = claimWorkflowWait(ctx, tx, p[0], p[1], "place:"+p[0]+"/"+p[1], json.RawMessage(`{"expired":false,"value":null}`)); err != nil {
			return err
		}
		resumed[p[0]] = true
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for run := range resumed {
		s.workflows.wakeRun(run)
	}
	s.workflows.runUpdated()
	return nil
}

func (s *Server) recoverWorkflowPlaces() {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err == nil {
		defer tx.Rollback()
		err = s.commitWorkflowPlaces(s.ctx, tx)
	}
	if err != nil && s.ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "recover workflow pool:", err)
	}
}

func (s *Server) awaitWorkflowPlaces(ctx context.Context, id string, interrupt <-chan struct{}) (bool, error) {
	value, ok := s.workflows.runs.Load(id)
	if !ok {
		return false, nil
	}
	job := value.(*workflowJob)
	for {
		job.wakeMu.Lock()
		changed := job.wake
		job.wakeMu.Unlock()
		var live, returning bool
		err := s.exportReaders.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE run_id=? AND status IN ('running','waiting') AND ended_at IS NULL),
  EXISTS(SELECT 1 FROM workflow_pool_places WHERE run_id=? AND state='returning')`, id, id).Scan(&live, &returning)
		if err != nil || !live || !returning {
			return live, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-interrupt:
			return false, nil
		case <-changed:
		}
	}
}
