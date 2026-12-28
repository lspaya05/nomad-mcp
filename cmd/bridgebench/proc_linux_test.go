package main

import (
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	t.Parallel()
	const stat = "7 (a ) name) S 1 1 1 0 -1 0 0 0 0 0 250 50 0 0 20 0 5 0 100 0 0"
	got, err := parse(stat, "1000 300 200 1 0 400 0", 4096)
	if want := (sample{memory: 300 * 4096, cpu: 3 * time.Second}); err != nil || got != want {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
	for _, bad := range [][2]string{{"", "1 2"}, {stat, ""}, {"7 (x) S 1", "1 2"}} {
		if _, err := parse(bad[0], bad[1], 4096); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
