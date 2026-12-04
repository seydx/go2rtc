package core

import (
	"slices"
	"sync"
	"testing"

	"github.com/pion/rtp"
)

func moveTestReceiver() *Receiver {
	return NewReceiver(nil, &Codec{Name: CodecH264, ClockRate: 90000})
}

func countingSender() (*Sender, *int) {
	count := 0
	s := NewSender(nil, &Codec{Name: CodecH264, ClockRate: 90000})
	s.Output = func(*Packet) { count++ }
	s.Input = func(*Packet) { count++ }
	return s, &count
}

func TestRetireForwardsLateAttaches(t *testing.T) {
	oldRecv := moveTestReceiver()
	newRecv := moveTestReceiver()

	oldRecv.Retire(newRecv)

	// the consumer picked oldRecv up before the swap and attaches after it
	late, hits := countingSender()
	late.WithParent(oldRecv)

	newRecv.Input(&rtp.Packet{})
	if *hits == 0 {
		t.Fatal("a sender attached to a retired receiver gets nothing")
	}
	if !late.Node.Attached() {
		t.Fatal("the late sender is not attached to the successor")
	}
}

func TestRetireKeepsTheTargetsOwnChildren(t *testing.T) {
	oldRecv := moveTestReceiver()
	newRecv := moveTestReceiver()

	early, earlyHits := countingSender()
	early.WithParent(newRecv)

	moved, movedHits := countingSender()
	moved.WithParent(oldRecv)

	oldRecv.Retire(newRecv)

	newRecv.Input(&rtp.Packet{})
	if *earlyHits == 0 {
		t.Fatal("the target's own child was dropped by the move")
	}
	if *movedHits == 0 {
		t.Fatal("the moved child gets nothing")
	}
}

// a consumer that starts while a reconnect moves it onto the new receiver
func TestSenderStartWhileRetired(t *testing.T) {
	for range 1000 {
		oldRecv := moveTestReceiver()
		newRecv := moveTestReceiver()
		s := NewSender(nil, oldRecv.Codec)
		s.Handler = func(*Packet) {}
		s.WithParent(oldRecv)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			oldRecv.Retire(newRecv)
		}()
		go func() {
			defer wg.Done()
			<-start
			s.Start()
		}()
		close(start)
		wg.Wait()

		if !s.Node.Attached() || !slices.Equal(newRecv.children(), []*Node{&s.Node}) {
			t.Fatal("sender not moved")
		}
		s.Close()
		s.Wait()
	}
}
