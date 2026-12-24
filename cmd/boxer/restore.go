package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
)

// snapshotRow is one snapshot as `boxer restore` lists it.
type snapshotRow struct {
	ID       string    `json:"id"`
	Worktree string    `json:"worktree"`
	Time     time.Time `json:"time"`
	Commit   string    `json:"commit,omitempty"`
	Files    int       `json:"files"` // that can be put back
	Bytes    int64     `json:"bytes"`
	NotKept  []string  `json:"not_kept,omitempty"`
}

// restoreCmd lists the copies boxer made of uncommitted work, or puts one back.
func restoreCmd(args []string, stdout, stderr io.Writer) int {
	id, rest := firstOperand(args)
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	all := fs.Bool("all", false, "list the snapshots of every worktree, deleted ones included")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.SetOutput(stderr)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if fs.NArg() > 0 || id != "" && *all {
		fmt.Fprintln(stderr, "usage: boxer restore [--all] [--json] | boxer restore <id> [--json]")
		return 2
	}
	wt, repo := cwdRoot()
	if id == "" {
		if *all {
			wt = ""
		}
		return listSnapshots(wt, *asJSON, stdout)
	}
	cfg, _, _ := box.LoadTrusted(wt, repo) // for min_free_gb: a configuration that does not load must not keep work from its owner
	r, err := box.RestoreSnapshot(id, cfg.MinFreeGB)
	if err != nil {
		emit(stdout, errorRow(err), *asJSON)
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !emit(stdout, r, *asJSON) {
		fmt.Fprintf(stdout, "boxer: restored %s from snapshot %s in %s\n", plural(len(r.Files), "file", "files"), r.ID, r.Worktree)
		if r.Before != "" {
			fmt.Fprintf(stdout, "boxer: what was there is snapshot %s; to go back: boxer restore %s\n", r.Before, r.Before)
		}
	}
	for _, p := range sortedMapKeys(r.Left) {
		fmt.Fprintf(stderr, "boxer: not restored: %s: %s\n", p, r.Left[p])
	}
	if len(r.Left) > 0 {
		return 1
	}
	return 0
}

func listSnapshots(wt string, asJSON bool, stdout io.Writer) int {
	rows := []snapshotRow{}
	for _, s := range box.Snapshots(wt) {
		row := snapshotRow{ID: s.ID, Worktree: s.Worktree, Time: s.Time, Commit: s.Commit}
		for _, f := range s.Files {
			if f.Left != "" {
				row.NotKept = append(row.NotKept, f.Path)
			} else if !f.Gone {
				row.Files++
				row.Bytes += f.Size
			}
		}
		rows = append(rows, row)
	}
	if emit(stdout, rows, asJSON) {
		return 0
	}
	if len(rows) == 0 {
		if wt == "" {
			fmt.Fprintln(stdout, "boxer: no snapshots")
		} else {
			fmt.Fprintln(stdout, "boxer: no snapshots of this worktree; `boxer restore --all` lists every worktree's")
		}
		return 0
	}
	for _, r := range rows {
		line := fmt.Sprintf("%s  %s  %4d files %10s", r.ID, r.Time.Local().Format("2006-01-02 15:04:05"), r.Files, box.HumanBytes(r.Bytes))
		if r.Commit != "" {
			line += "  on " + r.Commit[:12]
		}
		if wt == "" {
			line += "  " + r.Worktree
		}
		if len(r.NotKept) > 0 {
			line += "  not kept: " + strings.Join(r.NotKept, ", ")
		}
		fmt.Fprintln(stdout, line)
	}
	fmt.Fprintln(stdout, "boxer: to put one back: boxer restore <id>")
	return 0
}
