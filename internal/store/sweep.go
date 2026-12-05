package store

import (
	"context"
	"errors"
	"strings"

	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
)

// workspaceTablesAll is every table with rows per workspace.
func workspaceTablesAll() []string {
	all := make([]string, 0, len(deletedTables)+len(cascadeTables)+1)
	all = append(all, deletedTables...)
	all = append(all, cascadeTables...)
	return append(all, settingsTable)
}

// WorkspaceIDs returns up to limit distinct ids of the workspaces billing holds rows for (any table), in ascending
// order, after the id `after` ("" for the first page). With scope the ids are limited to it (tests that share a
// database).
func (s *Store) WorkspaceIDs(ctx context.Context, after string, limit int, scope []string) ([]string, error) {
	parts := make([]string, 0, len(workspaceTablesAll()))
	for _, t := range workspaceTablesAll() {
		parts = append(parts, `SELECT workspace_id::text AS id FROM `+t+` WHERE workspace_id::text > $1 AND ($3::text[] IS NULL OR workspace_id::text = ANY ($3))`)
	}
	// each branch is cut to `limit` ids before the union, so a table with many rows of one workspace costs one index
	// descent per branch
	for i, p := range parts {
		parts[i] = `(SELECT DISTINCT id FROM (` + p + `) x ORDER BY id LIMIT $2)`
	}
	var scopeArg any
	if scope != nil {
		scopeArg = scope
	}
	rows, err := s.pool.Query(ctx, `SELECT id FROM (`+strings.Join(parts, ` UNION `)+`) u ORDER BY id LIMIT $2`, after, limit, scopeArg)
	if err != nil {
		return nil, wrapDB(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, wrapDB(err)
}

// HasDirectory reports whether the workspace directory is configured (the sweep needs it).
func (s *Store) HasDirectory() bool { return s.dir != nil }

// SweepOrphans removes the rows of the workspaces that the workspace service no longer knows (see
// workspaceclient.Sweeper for the safeguards). It does nothing without a workspace directory. scope limits it to some
// workspaces (tests).
func (s *Store) SweepOrphans(ctx context.Context, scope []string) (workspaceclient.SweepResult, error) {
	if s.dir == nil {
		return workspaceclient.SweepResult{}, errors.New("the workspace directory is not configured")
	}
	sw := workspaceclient.Sweeper{
		Dir: s.dir,
		List: func(ctx context.Context, after string, limit int) ([]string, error) {
			return s.WorkspaceIDs(ctx, after, limit, scope)
		},
		Remove: s.DeleteWorkspace,
	}
	return sw.Run(ctx)
}
