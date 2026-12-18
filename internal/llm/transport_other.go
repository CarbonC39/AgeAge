//go:build !unix && !windows

package llm

func connectionInterrupted(error) bool { return false }
