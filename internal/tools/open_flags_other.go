//go:build !unix

package tools

import "os"

const readOnlyOpenFlags = os.O_RDONLY
