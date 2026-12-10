package slabs

import (
	"sync"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
)

type RepairEvent struct {
	SequenceID string

	Cause     string
	Direction string
	HostKey   types.PublicKey
	ShardRoot string
	Usage     proto.Usage
	Bytes     uint64
	Elapsed   time.Duration
	OK        bool
	Err       string

	Note string
}

type RepairRecorder interface {
	RecordRepair(RepairEvent)
}

type RepairEventBuffer struct {
	mu     sync.Mutex
	events []RepairEvent
}

func NewRepairEventBuffer() *RepairEventBuffer {
	return &RepairEventBuffer{}
}

func (b *RepairEventBuffer) RecordRepair(ev RepairEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, ev)
}

func (b *RepairEventBuffer) Drain() []RepairEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.events) == 0 {
		return nil
	}
	events := b.events
	b.events = nil
	return events
}
