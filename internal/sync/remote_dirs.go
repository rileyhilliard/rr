package sync

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// This file reads what is on a host: the directories beside a project's own,
// their markers, and what earlier removals left in the trash.

// syncedDir is one directory beside the project's own on the host.
type syncedDir struct {
	name string
	// marker is the provenance marker found inside, nil when there is none.
	marker *SourceMarker
	// markerBroken means there is a marker but it couldn't be read, so nobody
	// can say whose directory it is.
	markerBroken bool
	// markerText is what the marker says, up to maxMarkerBytes, "" when there is none.
	markerText string
}

// What listScript says each record is.
const (
	recordUnmarked = "unmarked" // a directory without a marker
	recordMarked   = "marked"   // a directory, followed by its marker's text
	recordTrash    = "trash"    // a trash entry, followed by the host's clock
)

// maxMarkerBytes is how much of a marker is read. rr writes less than 1 KB. What
// comes back to the host with a removal has to fit in one argument.
const maxMarkerBytes = "16384"

// listScript prints every directory in $1 with its marker, then what is in the
// trash, all in one round trip. A record is three fields: name, kind and text,
// each ended by a NUL, the one byte neither a file name nor a marker can hold.
// The NUL before the first record cuts off anything the login shell printed.
// A directory that can't be entered may have a marker, so it's listed with an
// empty one, which counts as broken.
// Hidden directories don't match the glob, and symlinks are skipped: removing
// one frees nothing, and what it points at isn't in $1.
const listScript = `printf '\0'
[ -d "$1" ] || exit 0
CDPATH= cd "$1" || exit 1
for dir in *; do
  if [ ! -d "$dir" ] || [ -L "$dir" ]; then continue; fi
  marker="$dir/` + sourceMarkerFile + `"
  if [ ! -x "$dir" ]; then
    printf '%s\0` + recordMarked + `\0\0' "$dir"
  elif [ -e "$marker" ] || [ -L "$marker" ]; then
    printf '%s\0` + recordMarked + `\0' "$dir"
    head -c ` + maxMarkerBytes + ` "$marker" 2>/dev/null | LC_ALL=C tr -d '\000'
    printf '\0'
  else
    printf '%s\0` + recordUnmarked + `\0\0' "$dir"
  fi
done
trash="` + trashDir + `"
if [ ! -L "$trash" ]; then
  for entry in "$trash"/*; do
    [ -e "$entry" ] || continue
    printf '%s\0` + recordTrash + `\0%s\0' "$entry" "$(date +%s)"
  done
fi
exit 0`

// listRemoteDirs lists the directories in parent and the entries left in its
// trash. A parent that doesn't exist yet has neither.
func listRemoteDirs(conn *host.Connection, parent string) ([]syncedDir, []trashEntry, error) {
	listing, err := runScript(conn, listScript, parent)
	if err != nil {
		return nil, nil, scriptError(err,
			fmt.Sprintf("Couldn't list the synced directories in %s", parent),
			"Check the SSH connection and that the directory is readable.")
	}
	return parseListing(listing)
}

// parseListing reads listScript's output. Anything that isn't whole records is
// an error, because a misread listing could pair a marker with the wrong name.
func parseListing(listing string) ([]syncedDir, []trashEntry, error) {
	_, records, started := strings.Cut(listing, "\x00")
	fields := strings.Split(records, "\x00")
	const recordFields = 3
	if !started || len(fields)%recordFields != 1 || fields[len(fields)-1] != "" {
		return nil, nil, errors.New(errors.ErrSync,
			"The host's list of synced directories is incomplete",
			"Nothing was removed. Try again, and check the host's disk and connection if it keeps happening.")
	}

	var dirs []syncedDir
	var trash []trashEntry
	for i := 0; i+recordFields < len(fields); i += recordFields {
		name, kind, text := fields[i], fields[i+1], fields[i+2]
		switch kind {
		case recordUnmarked:
			dirs = append(dirs, syncedDir{name: name})
		case recordMarked:
			dirs = append(dirs, newMarkedDir(name, text))
		case recordTrash:
			hostNow, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return nil, nil, errors.WrapWithCode(err, errors.ErrSync,
					fmt.Sprintf("The host's clock says %q instead of a time", text),
					"Check that date +%s works on the host.")
			}
			trash = append(trash, newTrashEntry(name, time.Unix(hostNow, 0)))
		default:
			return nil, nil, errors.New(errors.ErrSync,
				fmt.Sprintf("The host's list of synced directories has an unknown entry %q", kind),
				"Nothing was removed. Please report this as a bug.")
		}
	}
	return dirs, trash, nil
}

// newMarkedDir builds the entry for a directory with a marker in it.
func newMarkedDir(name, markerText string) syncedDir {
	var marker SourceMarker
	if err := json.Unmarshal([]byte(markerText), &marker); err != nil {
		return syncedDir{name: name, markerBroken: true, markerText: markerText}
	}
	return syncedDir{name: name, marker: &marker, markerText: markerText}
}
