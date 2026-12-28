//go:build !linux && !windows

package main

import "errors"

func restrict(string) error { return nil }

func read(int) (sample, error) { return sample{}, errors.New("only Linux and Windows are supported") }
