//go:build !unix

package creds

import "os"

func privateFileOwned(os.FileInfo) bool { return true }

func openPrivateFile(path string) (*os.File, error) { return os.Open(path) }
