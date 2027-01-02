package lock

// The info.json of a shared lock itself.

import "encoding/json"

// groupCommand is what an older rr shows as the command of a shared lock.
const groupCommand = "shared by several rr runs"

// groupInfo is the info.json of a shared lock itself. It's there for an rr that
// doesn't know shared locks, which takes it for one run's. Its pid is 0, which
// that rr never counts as dead, so it waits for as long as some run touches the
// file.
type groupInfo struct {
	LockInfo
	Shared int `json:"shared"` // how many slots there are
}

// newGroupInfo is the info.json of a shared lock that opener's run opens.
func newGroupInfo(opener *LockInfo, slots int) ([]byte, error) {
	return json.Marshal(groupInfo{
		LockInfo: LockInfo{
			User: opener.User, Hostname: opener.Hostname, MachineToken: opener.MachineToken,
			Started: opener.Started, Command: groupCommand,
		},
		Shared: slots,
	})
}
