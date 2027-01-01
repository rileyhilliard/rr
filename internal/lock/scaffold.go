package lock

// Keeps the linter from calling the contracts unused until Acquire is built on
// them.
var _ = []any{
	(*asker).readHostState, (*asker).joinShared, (*asker).leaveShared, (*asker).takeOverShared, (*asker).addSlot, (*asker).dropSlot,
	(*hostState).admit, (*hostState).waitFor, (*hostState).demand, (*hostState).freeSlots,
	request.wantsWhole, dirsOverlap, withMutex, exitMutexBusy,
	acquireOptions{}.whole, acquireOptions{}.idleOnly, Usage{}.state,
	joined, joinFull, joinSameDir, joinHeld, joinBusy, lockFree, lockWhole, lockShared,
	share{}.dir, share{}.slots,
	request{slots: 0, dir: "", dirHash: "", resuming: false, ticket: "", noPlace: false, idleOnly: false},
	hostState{kind: 0, holder: nil, heartbeat: 0, capacity: 0, runs: nil, tickets: nil, dir: ""},
	sharedRun{key: "", raw: nil, info: nil, heartbeat: 0, dir: "", slots: nil, retired: false},
	ticketState{ticketPlace: ticketPlace{}, run: QueuedRun{}},
}
