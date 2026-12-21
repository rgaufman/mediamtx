package errordumper

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDumperReport(t *testing.T) {
	done := make(chan struct{})

	c := &Dumper{
		OnReport: func(v uint64, last error) {
			require.Equal(t, uint64(1), v)
			require.EqualError(t, last, "test error")
			close(done)
		},
	}
	c.Start()
	defer c.Stop()

	c.Add(fmt.Errorf("test error"))

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Errorf("should not happen")
	}
}

func TestDumperRateLimit(t *testing.T) {
	type report struct {
		v    uint64
		last string
	}
	var reports []report

	c := &Dumper{
		OnReport: func(v uint64, last error) {
			reports = append(reports, report{v, last.Error()})
		},
	}

	start := time.Now()
	total := uint64(0)

	// 5 errors per second for 3 minutes, checked every second.
	for i := 0; i < 180; i++ {
		for j := 0; j < 5; j++ {
			c.Add(fmt.Errorf("err %d", i))
			total++
		}
		c.report(start.Add(time.Duration(i)*time.Second), false)
	}

	// first occurrence is immediate, then one summary per 60 s
	require.Equal(t, []report{
		{5, "err 0"},
		{300, "err 60"},
		{300, "err 120"},
	}, reports)

	// the remaining errors are flushed on stop and the total is exact
	c.report(start.Add(180*time.Second), true)
	sum := uint64(0)
	for _, r := range reports {
		sum += r.v
	}
	require.Equal(t, total, sum)
	require.Equal(t, total, c.Get())

	// a new burst after a quiet period is reported promptly
	reports = nil
	c.Add(fmt.Errorf("new"))
	c.report(start.Add(400*time.Second), false)
	require.Equal(t, []report{{1, "new"}}, reports)
}

func TestDumperDoNotReport(t *testing.T) {
	c := &Dumper{
		OnReport: func(_ uint64, _ error) {
			t.Errorf("should not happen")
		},
	}
	c.Start()
	defer c.Stop()

	<-time.After(2 * time.Second)
}
