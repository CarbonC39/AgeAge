//go:build !unix

package config

import "os"

func privateDirOwned(os.FileInfo) bool { return true }
