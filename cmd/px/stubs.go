package main

import (
	"database/sql"
	"errors"
	"flag"
)

type mirror struct{}

func startMirror(in *instance, w *writer, db *sql.DB) (*mirror, error) { return nil, nil }
func (m *mirror) stop()                                                {}
func (p *proxy) mirrorJob(r *row, dest string)                         {}

func todo(fs *flag.FlagSet) func([]string) error {
	return func([]string) error { return errors.New("todo") }
}

var (
	setupPrune, setupStatic, setupFmt = todo, todo, todo
	pruneHelp, staticHelp             = "", ""
)
