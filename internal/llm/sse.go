package llm

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// readSSEData streams Server-Sent Events `data:` payloads from r using bufio.Reader
// instead of bufio.Scanner so arbitrarily large single-line JSON payloads (such as
// OpenAI Responses `response.completed` events with large tool outputs or encrypted
// reasoning blocks) never fail with "bufio.Scanner: token too long".
//
// Returning (true, nil) from onData stops reading early without error.
func readSSEData(r io.Reader, onData func(data string) (stop bool, err error)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, ":") && strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				stop, cbErr := onData(data)
				if cbErr != nil {
					return cbErr
				}
				if stop {
					return nil
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}
