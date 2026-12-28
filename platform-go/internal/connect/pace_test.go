package connect

import (
	"testing"
	"time"
)

func TestABusySourceGetsLongerPauses(t *testing.T) {
	slow := int64(1000)
	a := assignment{PagePause: 100, SlowPage: &slow}
	for took, want := range map[time.Duration]time.Duration{10 * time.Millisecond: 100 * time.Millisecond, time.Second: time.Second, time.Hour: longestPause} {
		if got := a.pause(took); got != want {
			t.Errorf("after %v: %v, want %v", took, got, want)
		}
	}
	if got := (assignment{}).pause(time.Hour); got != 0 {
		t.Errorf("without settings: %v", got)
	}
}
