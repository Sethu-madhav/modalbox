package core

import (
	"errors"
	"fmt"
)

// ErrNameReserved is returned by ReserveName while someone else has the name.
var ErrNameReserved = errors.New("name is reserved")

// ReserveName claims name among all modalbox processes that share the state
// directory, before a box of that name exists. The claim ends when release is
// called or when this process ends, even if it is killed.
func ReserveName(name string) (release func(), err error) {
	dir, err := defaultLockDir()
	if err != nil {
		return nil, err
	}
	// Box names have no "_", so this is never the lock of a box.
	release, err = tryFileLock(dir, "reserve_"+name, false)
	if errors.Is(err, errLockHeld) {
		return nil, fmt.Errorf("%w: %s", ErrNameReserved, name)
	}
	return release, err
}
