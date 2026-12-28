//go:build !unix

package tools

import (
	"os"
	"strconv"
)

func commandExit(state *os.ProcessState) (code, signal int) {
	return state.ExitCode(), 0
}

func exitSignalName(sig int) string {
	return signalName(strconv.Itoa(sig))
}
