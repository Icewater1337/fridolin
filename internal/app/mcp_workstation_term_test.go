package app

import (
	"bytes"
	"testing"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

func fakeReads(outs ...nodeproto.TerminalOutput) func(int64, int) (nodeproto.TerminalOutput, error) {
	i := 0
	return func(int64, int) (nodeproto.TerminalOutput, error) {
		if i >= len(outs) {
			return nodeproto.TerminalOutput{}, nil
		}
		i++
		return outs[i-1], nil
	}
}

func TestSettleReadsStopsAtGap(t *testing.T) {
	t.Parallel()
	code := 3
	o, _ := settleReads(fakeReads(
		nodeproto.TerminalOutput{Data: bytes.Repeat([]byte("a"), 100), Next: 100},
		nodeproto.TerminalOutput{Data: bytes.Repeat([]byte("b"), 100), Offset: 500, Next: 600, Dropped: true, Closed: true, ExitCode: &code},
	), 0, 0)
	if len(o.Data) != 100 || o.Next != 100 || o.Dropped || o.Closed || o.ExitCode != nil {
		t.Fatalf("got len %d next %d dropped %v closed %v exit %v", len(o.Data), o.Next, o.Dropped, o.Closed, o.ExitCode)
	}
}

func TestSettleReadsCapsAtMax(t *testing.T) {
	t.Parallel()
	code := 0
	n := nodeproto.MaxTerminalRead
	o, _ := settleReads(fakeReads(
		nodeproto.TerminalOutput{Data: make([]byte, n-1), Next: int64(n - 1)},
		nodeproto.TerminalOutput{Data: make([]byte, n), Offset: int64(n - 1), Next: int64(2*n - 1), Closed: true, ExitCode: &code},
	), 0, 0)
	if len(o.Data) != n || o.Next != int64(n) || o.Closed || o.ExitCode != nil {
		t.Fatalf("got len %d next %d closed %v exit %v", len(o.Data), o.Next, o.Closed, o.ExitCode)
	}
}
