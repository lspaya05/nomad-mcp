package main

// execute runs the target as a child: Windows cannot replace a process.
func execute(target string, args []string) (int, error) { return runChild(target, args) }
