// Package live is the realtime message of billing: what a change of a workspace tells the devices. The service (after
// a write RPC) and the worker (after a job that writes) publish it on the same topic, so both import this package.
package live

import (
	"context"
	"slices"

	"github.com/huponx/gocommon/logging"
	"github.com/huponx/gocommon/realtime"
	"go.uber.org/zap"
)

// What a change touched: the hint of an event (no data travels; the devices read again).
const (
	EntityBills     = "bills"
	EntityTemplates = "templates"
	EntitySettings  = "settings"
)

// Event is the message of the topic of a workspace.
type Event struct {
	Entity string `json:"entity"`
}

// Topic is the pub/sub topic of the changes of a workspace.
func Topic(workspaceID string) string { return "billing:ws:" + workspaceID }

// Publish tells the devices of a workspace that something changed. It runs after the commit; a failure is only logged
// because a lost message is covered by the refetch the devices make on reconnect and on focus. A nil bus publishes
// nothing.
func Publish(ctx context.Context, bus *realtime.Bus, workspaceID, entity string) {
	if err := bus.Publish(context.WithoutCancel(ctx), Topic(workspaceID), Event{Entity: entity}); err != nil {
		logging.FromCtx(ctx).Warn("publish realtime event", zap.String("workspace", workspaceID), zap.String("entity", entity), zap.Error(err))
	}
}

// PublishAll publishes one entity to every workspace of the list (each once).
func PublishAll(ctx context.Context, bus *realtime.Bus, entity string, workspaceIDs []string) {
	seen := make([]string, 0, len(workspaceIDs))
	for _, ws := range workspaceIDs {
		if ws == "" || slices.Contains(seen, ws) {
			continue
		}
		seen = append(seen, ws)
		Publish(ctx, bus, ws, entity)
	}
}
