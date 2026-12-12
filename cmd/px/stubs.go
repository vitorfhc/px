package main

import (
	"errors"
	"flag"
)

func todo(fs *flag.FlagSet) func([]string) error {
	return func([]string) error { return errors.New("todo") }
}

var (
	setupPrune = todo
	pruneHelp  = ""
)
