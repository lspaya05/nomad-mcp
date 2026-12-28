package system

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// Ask is Confirm on a real machine. It reads the terminal and not stdin, which
// holds the script when the program was started by `curl | sh`.
func Ask(question string) (bool, error) {
	name := "/dev/tty"
	if runtime.GOOS == "windows" {
		name = "CONIN$"
	}
	tty, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return false, errors.New("there is no terminal to ask at")
	}
	defer tty.Close()
	fmt.Fprint(os.Stderr, question+" [y/N] ")
	line, err := bufio.NewReader(tty).ReadString('\n')
	if errors.Is(err, io.EOF) {
		err = nil
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", err
}
