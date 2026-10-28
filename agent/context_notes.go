package agent

import (
	"fmt"
	"io"
	"os"
)

// Notes are refreshed at each call, outside the stable system/history prefix.
func (a *Agent) contextNotesBlock() string {
	path := a.contextMDPath()
	block := fmt.Sprintf("\n<context_notes path=%q>\n", path)
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		data, readErr := io.ReadAll(io.LimitReader(f, 8001))
		if readErr == nil {
			runes := []rune(string(data))
			if len(runes) > 2000 {
				runes = runes[:2000]
			}
			block += string(runes)
			if len(data) > 8000 || len([]rune(string(data))) > 2000 {
				block += "\n[Notes truncated at 2000 characters; use file_read for the full file.]"
			}
		} else {
			block += "[Notes could not be read.]"
		}
	} else if !os.IsNotExist(err) {
		block += "[Notes could not be read.]"
	}
	return block + "\n</context_notes>"
}
