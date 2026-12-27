package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"text/tabwriter"

	"github.com/pixie-sh/memory-sharing-mcp/internal/keys"
	"github.com/pixie-sh/memory-sharing-mcp/internal/replica"
)

// syncDBPath is the master's replication state file.
func syncDBPath(cfg config) string { return filepath.Join(cfg.StateDir, "sync.db") }

// syncCmd inspects and settles replication state. It only touches sync.db; the
// running service applies decisions on its next run.
func syncCmd(cmd string, args []string, cfg config, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: memory-sharing-mcp sync status | sync conflicts [--all] | sync decide <id> local|remote|retry|dismiss | sync reset")
		return 2
	}
	if err := keys.OwnerDir(cfg.StateDir); err != nil {
		return report(stderr, err)
	}
	db, err := replica.OpenDB(syncDBPath(cfg))
	if err != nil {
		return report(stderr, err)
	}
	defer db.Close()
	switch {
	case cmd == "sync status" && len(args) == 0:
		cps, err := db.Checkpoints()
		if err != nil {
			return report(stderr, err)
		}
		cs, err := db.Conflicts(false)
		if err != nil {
			return report(stderr, err)
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PEER\tDIRECTION\tCURSOR\tUPDATED")
		for _, c := range cps {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", c.Endpoint, c.Direction, c.Cursor, c.Updated)
		}
		tw.Flush()
		fmt.Fprintf(stdout, "unsettled flagged changes: %d\n", len(cs))
		return 0
	case cmd == "sync conflicts" && (len(args) == 0 || len(args) == 1 && args[0] == "--all"):
		cs, err := db.Conflicts(len(args) == 1)
		if err != nil {
			return report(stderr, err)
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tKIND\tDIRECTION\tMEMORY\tSTATUS\tDECISION\tCREATED\tREASON")
		for _, c := range cs {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.Kind, c.Direction, c.MemoryID, c.Status, c.Decision, c.Created, c.Reason)
		}
		tw.Flush()
		return 0
	case cmd == "sync decide" && len(args) == 2:
		id, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil {
			return usage()
		}
		if err := db.Decide(id, args[1]); err != nil {
			return report(stderr, err)
		}
		fmt.Fprintf(stdout, "decided %d: %s (applied on the next sync run)\n", id, args[1])
		return 0
	case cmd == "sync reset" && len(args) == 0:
		if err := db.Reset(); err != nil {
			return report(stderr, err)
		}
		fmt.Fprintln(stdout, "cursors and peer identities cleared; the next run starts over")
		return 0
	}
	return usage()
}
