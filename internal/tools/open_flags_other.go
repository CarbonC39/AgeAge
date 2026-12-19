//go:build !unix

package tools

import "os"

const readOnlyOpenFlags = os.O_RDONLY

func mayHaveLinks(info os.FileInfo) bool {
	return true
}
