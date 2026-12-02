package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"modernc.org/sqlite"
)

func layoutCommandHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

func taskFolderFailure(op, detail string, cause object) error {
	v := object{"_tag": "TaskFolderError", "operation": op, "detail": detail}
	if cause != nil {
		v["cause"] = cause
	}
	return &rpcFailure{v}
}

var sqliteRecoveryMessages = map[int]string{
	5:  "The T3 Code server database is busy (SQLITE_BUSY). Wait a moment, then retry. If this keeps happening, check for another T3 Code process using the same data directory on the server.",
	6:  "The T3 Code server database is locked (SQLITE_LOCKED). Wait a moment, then retry. If this keeps happening, check the server logs for the process holding the database lock.",
	8:  "The T3 Code server database is read-only (SQLITE_READONLY). On the machine running the server, check that its data directory is writable and its disk is mounted read-write, then retry.",
	10: "The T3 Code server could not read or write its database (SQLITE_IOERR). On the machine running the server, check free disk space and disk health, then retry. If it still fails, check the server logs.",
	11: "The T3 Code server database appears damaged (SQLITE_CORRUPT). Preserve the server data directory and check the server logs before restoring a database backup.",
	13: "The T3 Code server could not save this change because its database or disk is full (SQLITE_FULL). Free space on the machine running the server, then retry. If space is available, check the server logs for a database size limit.",
	14: "The T3 Code server could not open a database file (SQLITE_CANTOPEN). On the machine running the server, check free disk space and that its data and temporary directories exist and are writable, then retry. If it still fails, check the server logs.",
	26: "The T3 Code server could not read its database file (SQLITE_NOTADB). Preserve the server data directory and check the configured database path and server logs before restoring a database backup.",
}

func databaseErrorDetail(err error) string {
	var dbErr *sqlite.Error
	if errors.As(err, &dbErr) {
		if msg := sqliteRecoveryMessages[dbErr.Code()&255]; msg != "" {
			return msg
		}
	}
	return "The T3 Code server could not complete this database request. Retry once; if it still fails, check the server logs for the database error."
}

func sqliteFailure(err error) object {
	const name = "effect/sql/SqlError"
	detail := err.Error()
	stage, kind := "Failed to execute statement", "UnknownError"
	var dbErr *sqlite.Error
	if errors.As(err, &dbErr) {
		code := dbErr.Code()
		detail = strings.TrimSuffix(strings.TrimSuffix(detail, " (SQLITE_BUSY)"), " ("+strconv.Itoa(code)+")")
		if _, msg, ok := strings.Cut(detail, ": "); ok {
			detail = msg
		}
		switch code & 255 {
		case 1:
			if detail != "malformed JSON" {
				stage = "Failed to prepare statement"
			}
		case 3:
			kind = "AuthorizationError"
		case 5, 6:
			kind = "LockTimeoutError"
		case 14:
			kind = "ConnectionError"
		case 19:
			kind = "ConstraintError"
		case 23:
			kind = "AuthenticationError"
		}
		if code == 2067 {
			kind = "UniqueViolation"
		}
	}
	return namedCause(name, stage, namedCause(name+"/"+kind, stage, namedCause("Error", detail, nil)))
}

func sqliteReadFailure(err error) object {
	dbCause := sqliteFailure(err)
	// The upstream read-only client reports execution even for a missing table.
	if dbCause["message"] == "Failed to prepare statement" {
		dbCause["message"] = "Failed to execute statement"
		asObject(dbCause["cause"])["message"] = dbCause["message"]
	}
	return dbCause
}

func persistenceSQLCause(operation string, err error) object {
	message := "SQL error in " + operation
	var dbErr *sqlite.Error
	if errors.As(err, &dbErr) {
		// modernc prefixes its diagnostic with sqlite3_errstr before the optional statement message.
		head, _, _ := strings.Cut(dbErr.Error(), ": ")
		reason, _, _ := strings.Cut(head, " (")
		message += fmt.Sprintf(": SQLITE(%d) %s", dbErr.Code(), reason)
	}
	return namedCause("PersistenceSqlError", message, sqliteFailure(err))
}
func approvalFailure(e error) error {
	return taskFolderFailure("approve", "Could not read the worktree layout command approvals.", sqliteFailure(e))
}

func (s *Server) approveLayoutCommands(id string, approvals []any) (object, error) {
	for _, v := range approvals {
		a := asObject(v)
		var err error
		if a["command"] == nil {
			_, err = s.db.Exec("DELETE FROM layout_command_approvals WHERE project_id=? AND kind=?", id, a["kind"])
		} else {
			_, err = s.db.Exec(`INSERT INTO layout_command_approvals(project_id,kind,command_hash,approved_at) VALUES(?,?,?,?)
				ON CONFLICT(project_id,kind) DO UPDATE SET command_hash=excluded.command_hash, approved_at=excluded.approved_at`, id, a["kind"], layoutCommandHash(rawString(a, "command")), now())
		}
		if err != nil {
			return nil, approvalFailure(err)
		}
	}
	return s.layoutCommands(id)
}

func (s *Server) layoutCommands(id string) (object, error) {
	root, _, found, cause := s.storedFolderProject(id)
	if cause != nil {
		message := "Project store operation 'get' failed."
		return nil, taskFolderFailure("read", "Could not read the project: "+message, namedCause("ProjectStoreV2Error", message, cause))
	}
	if !found {
		return nil, taskFolderFailure("read", "Project "+id+" was not found.", nil)
	}
	layout := asObject(projectFile(root)["worktreeLayout"])
	commands := []object{}
	for _, kind := range []string{"create", "remove"} {
		cmd, ok := layout[kind].(string)
		if !ok {
			continue
		}
		var hash string
		err := s.db.QueryRow("SELECT command_hash FROM layout_command_approvals WHERE project_id=? AND kind=?", id, kind).Scan(&hash)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, approvalFailure(err)
		}
		commands = append(commands, object{"kind": kind, "command": cmd, "approved": hash == layoutCommandHash(cmd)})
	}
	return object{"commands": commands}, nil
}

func (s *Server) taskFolder(target string) (object, error) {
	return lookupTaskFolder(s.db, target)
}
func lookupTaskFolder(q queryer, target string) (object, error) {
	none := object{"taskFolder": nil}
	if !filepath.IsAbs(target) {
		return none, nil
	}
	named := filepath.Clean(target)
	candidates := []string{}
	for p := named; ; p = filepath.Dir(p) {
		candidates = append(candidates, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	// Missing components retain their spelling below the nearest resolvable ancestor.
	for _, p := range candidates {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		tail, _ := filepath.Rel(p, named)
		for q := filepath.Join(real, tail); ; q = filepath.Dir(q) {
			candidates = append(candidates, q)
			if filepath.Dir(q) == q {
				break
			}
		}
		break
	}
	var root, id, projectRoot, anchor, projectPath, repos string
	var isWorktree int
	err := q.QueryRow(`WITH candidates AS (SELECT value FROM json_each(?))
		SELECT root, project_id, project_root, anchor, project_path, project_is_worktree, repositories_json FROM task_folders
		WHERE root IN candidates OR real_root IN candidates ORDER BY length(root) DESC LIMIT 1`, jsonValue(candidates)).Scan(&root, &id, &projectRoot, &anchor, &projectPath, &isWorktree, &repos)
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil {
		return nil, taskFolderFailure("read", "Could not read task folders.", sqliteFailure(err))
	}
	if isWorktree != 0 && isWorktree != 1 {
		return nil, taskFolderFailure("read", "Could not read task folders.", namedCause("SchemaError", "Expected 0 | 1\n  at [0][\"projectIsWorktree\"]", nil))
	}
	fields := object{"root": root, "projectId": id, "projectRoot": projectRoot, "anchor": anchor, "projectPath": projectPath, "projectIsWorktree": isWorktree != 0}
	var repositories any
	if err = json.Unmarshal([]byte(repos), &repositories); err != nil {
		return nil, taskFolderFailure("read", "Could not read task folders.", namedCause("SchemaError", "Expected a valid JSON string\n  at [0][\"repositories\"]", nil))
	}
	fields["repositories"] = repositories
	shape := storageContracts.Roots["TaskFolder"]
	task, ok := decodeStoredShape(shape, fields, "")
	if !ok {
		return nil, taskFolderFailure("read", "Could not read task folders.", namedCause("SchemaError", settingShapeError(shape, fields, "[0]").Error(), nil))
	}
	return object{"taskFolder": task}, nil
}
