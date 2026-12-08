//go:build !unix

package config

import "os"

// owner is unknown where files have no unix owner.
func owner(os.FileInfo) (int, bool) { return 0, false }
