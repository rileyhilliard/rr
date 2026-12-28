package util

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
)

const savedIDNumBytes = 16

// savedIDRe matches a line holding a whole saved ID: savedIDNumBytes in hex.
var savedIDRe = regexp.MustCompile(`(?m)^[0-9a-f]{32}$`)

// SavedID returns the random ID kept in the file at path, creating it if the
// file has none. The directory must exist. It returns "" when the ID can't be
// saved: an unsaved one would be different in every rr process. The cause is
// dropped because callers have a working fallback for "".
//
// The ID is the first valid line of the file, and new IDs are only ever
// appended. Processes that start together may each append one, but they all
// read back the same first line, whether the file was missing or damaged.
func SavedID(path string) string {
	if id := readSavedID(path); id != "" {
		return id
	}
	if err := appendNewID(path); err != nil {
		return ""
	}
	return readSavedID(path)
}

// readSavedID returns the first valid ID in the file at path, or "" when the
// file is missing, unreadable or damaged.
func readSavedID(path string) string {
	content, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(savedIDRe.Find(content))
}

// appendNewID adds a random ID to the file at path, creating it if needed.
func appendNewID(path string) error {
	id := make([]byte, savedIDNumBytes)
	if _, err := rand.Read(id); err != nil {
		return err
	}
	// Readable by everyone, so that all users of a shared clone get the same ID
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644) // #nosec G302 -- the ID isn't a secret
	if err != nil {
		return err
	}
	// The leading newline separates the ID from a damaged last line. It has to
	// be one write, so that lines from two processes can't interleave.
	_, writeErr := f.WriteString("\n" + hex.EncodeToString(id) + "\n")
	return errors.Join(writeErr, f.Close())
}
