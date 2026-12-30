package logins

import "os"

// Windows inherits access from the user's profile and temp directory.
func privateDir(os.FileInfo) bool { return true }
