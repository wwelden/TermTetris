//go:build !unix

package Objects

import (
	"os"
	"os/signal"
	"syscall"
)

func (t *terminal) startSignals() {
	t.sigs = make(chan os.Signal, 1)
	signal.Notify(t.sigs, os.Interrupt, syscall.SIGTERM)
}

func (t *terminal) watchSignals() {
	go t.enter()
	<-t.sigs
	_ = t.leaveForGood(stalledOutput, "")
	os.Exit(1)
}

func (t *terminal) suspendJob() {} // no job control

func inForeground() bool { return true }

func discardUnread(int) {}
