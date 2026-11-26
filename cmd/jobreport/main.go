package main

import (
	"os"

	"github.com/rachlenko/gitlab-procs-exporter/internal/jobreport"
)

// run delegates to the shared engine and returns its exit code.
func run(argv []string) int { return jobreport.Main(argv) }

func main() { os.Exit(run(os.Args[1:])) }
