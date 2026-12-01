package server

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

type findRow struct {
	entry string
	run   any
	raw   []byte
	kind  string
	empty bool
}

func (r findRow) decode() (object, error) {
	const schema = "OrchestrationV2TurnItemJson"
	item, ok := decodeStoredJSON(schema, r.raw).(object)
	if !ok {
		return nil, &projectionSchemaError{schema, r.raw}
	}
	return item, nil
}

type findDocument struct {
	entry string
	run   any
	count int
}

func (d findDocument) match(occurrence int) object {
	return object{"entryId": d.entry, "runId": d.run, "occurrence": occurrence}
}

func findInteger(p object, key string) int {
	n, _ := p[key].(float64)
	return int(n)
}
func findSelection(docs []findDocument, p object, sequence int64) object {
	start := asObject(p["start"])
	total, requested := 0, 0
	entries := make([]object, 0)
	anchor, anchored := rawString(start, "entryId"), false
	for _, d := range docs {
		if !anchored && d.entry == anchor {
			anchored = true
			requested = total + min(d.count, findInteger(start, "occurrence"))
		}
		if d.count > 0 {
			entries = append(entries, object{"entryId": d.entry, "runId": d.run, "startIndex": total, "count": d.count})
		}
		total += d.count
	}
	active := 0
	if _, ok := p["index"]; ok {
		active = min(findInteger(p, "index"), max(0, total-1))
	} else if total > 0 {
		// Offsets use JS number addition before the modulo operation.
		if requested >= total {
			requested = 0
		}
		active = (int(float64(requested)+float64(findInteger(p, "offset")))%total + total) % total
	}
	var match object
	selected := 0
	for _, e := range entries {
		from := e["startIndex"].(int)
		if active < from+e["count"].(int) {
			match = object{"entryId": e["entryId"], "runId": e["runId"], "occurrence": active - from}
			selected = slices.IndexFunc(entries, func(n object) bool { return n["entryId"] == e["entryId"] })
			break
		}
	}
	if len(entries) > 17 {
		window := make([]object, 17)
		for i := range window {
			window[i] = entries[(selected+i-8+len(entries))%len(entries)]
		}
		entries = window
	}
	return object{"snapshotSequence": sequence, "totalMatches": total, "activeIndex": active, "match": match, "navigation": entries}
}

func findError(id string, err error) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2SearchThreadError", "cause": threadReadFailureCause(id, err)}}
}
func threadReadFailureCause(id string, err error) object {
	var read object
	if errors.Is(err, sql.ErrNoRows) {
		read = namedCause("ProjectionStoreThreadNotFoundError", "No orchestration projection exists for thread "+id+".", nil)
	} else {
		var detail object
		var schema *projectionSchemaError
		if errors.As(err, &schema) {
			detail = namedCause("SchemaError", schema.detail(), nil)
		} else {
			detail = sqliteFailure(err)
			var executed findExecutionError
			if errors.As(err, &executed) && detail["message"] == "Failed to prepare statement" {
				detail["message"] = "Failed to execute statement"
				asObject(detail["cause"])["message"] = detail["message"]
			}
		}
		read = namedCause("ProjectionStoreReadError", "Failed to read orchestration projection for thread "+id+".", detail)
	}
	return threadProjectionCause(id, read)
}
func threadProjectionCause(id string, read object) object {
	return namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+id+".", read)
}
func findProjectionFailure(id string, read object) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2SearchThreadError", "cause": threadProjectionCause(id, read)}}
}

var findFold = strings.NewReplacer("ς", "σ", "’", "'", "‘", "'")

func foldFind(s string) string { return findFold.Replace(strings.ToLower(s)) }

func (s *Server) findThread(ctx context.Context, p object, emit func(object) error) (object, error) {
	s.findCache.borrow()
	defer s.findCache.release()
	v, err := s.scanThread(ctx, p, emit)
	if err == nil && emit != nil {
		err = emit(v)
	}
	return v, err
}

func (s *Server) scanThread(ctx context.Context, p object, emit func(object) error) (object, error) {
	id := rawString(p, "threadId")
	if err := s.ensureLegacyTranscript(id); err != nil {
		return nil, findProjectionFailure(id, legacyTranscriptCause(id, err))
	}
	snap, err := s.findSnapshot(ctx, id, p)
	if err != nil {
		return nil, findError(id, err)
	}
	if snap.result != nil {
		return snap.result, nil
	}
	if err = snap.prepare(); err != nil {
		return nil, findError(id, err)
	}

	query := foldFind(rawString(p, "query"))
	docs := make([]findDocument, len(snap.rows))
	rendered := make([]findRendered, len(docs))
	seen := make([]bool, len(docs))
	count := func(i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[i] {
			return nil
		}
		row := snap.rows[i]
		var d findRendered
		if snap.previous != nil {
			d = snap.previous[i]
		} else {
			item, err := row.decode()
			if err != nil {
				return err
			}
			entry := rawString(item, "messageId")
			if row.kind == "proposed_plan" {
				entry = rawString(item, "id")
			}
			d = findRendered{entry: entry, run: item["runId"]}
			if !(row.kind == "assistant_message" && row.empty && snap.embedded[row.run]) {
				d.segments, d.length = renderFindItem(item, snap.cwd, p)
			}
		}
		n := 0
		for _, s := range d.segments {
			n += strings.Count(foldFind(s), query)
		}
		docs[i] = findDocument{d.entry, d.run, n}
		rendered[i] = d
		seen[i] = true
		return nil
	}
	if p["index"] == nil && findInteger(p, "offset") == 0 && len(docs) > 0 {
		start := asObject(p["start"])
		entry := rawString(start, "entryId")
		anchor := max(0, slices.IndexFunc(snap.rows, func(r findRow) bool { return r.entry == entry }))
		for step := 0; step <= len(docs); step++ {
			i := (anchor + step) % len(docs)
			if err = count(i); err != nil {
				return nil, findError(id, err)
			}
			d := docs[i]
			occ := 0
			if step == 0 && entry == snap.rows[i].entry {
				occ = min(findInteger(start, "occurrence"), d.count)
			}
			if occ < d.count {
				if emit != nil {
					if err = emit(object{"complete": false, "snapshotSequence": snap.sequence, "totalMatches": 1, "activeIndex": 0, "match": d.match(occ)}); err != nil {
						return nil, err
					}
				}
				break
			}
		}
	}
	for i := range docs {
		if err = count(i); err != nil {
			return nil, findError(id, err)
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	s.findCache.save(snap, docs, rendered)
	return findSelection(docs, p, snap.sequence), nil
}

func (c *socket) streamThreadFind(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	send := func(v object) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{v}}); err != nil {
			return err
		}
		select {
		case <-acks:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	_, err := c.findThread(ctx, f.Payload, send)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		c.failError(f.ID, err)
		return
	}
	c.writeExit(f.ID, object{"_tag": "Success", "value": nil})
}
