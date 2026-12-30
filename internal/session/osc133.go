package session

import (
	"strconv"
	"strings"
)

// OSC133Parser parses streaming shell integration sequences:
//
//	ESC ] 133 ; D [; <exit_code>] (BEL | ESC \)
//
// and invokes onCommandDone(exitCode) whenever a command finishes.
type OSC133Parser struct {
	state         int // 0=idle, 1=saw ESC, 2=in OSC body, 3=saw ESC inside OSC
	buf           []byte
	onCommandDone func(exitCode int)
}

func NewOSC133Parser(onCommandDone func(exitCode int)) *OSC133Parser {
	return &OSC133Parser{
		onCommandDone: onCommandDone,
	}
}

func (p *OSC133Parser) Feed(data []byte) {
	if p == nil || p.onCommandDone == nil {
		return
	}
	for _, b := range data {
		switch p.state {
		case 0:
			if b == 0x1b {
				p.state = 1
			}
		case 1:
			if b == ']' {
				p.state = 2
				p.buf = p.buf[:0]
			} else if b == 0x1b {
				p.state = 1
			} else {
				p.state = 0
			}
		case 2:
			if b == 0x07 { // BEL terminator
				p.handlePayload(string(p.buf))
				p.buf = p.buf[:0]
				p.state = 0
			} else if b == 0x1b {
				p.state = 3
			} else if len(p.buf) < 256 {
				p.buf = append(p.buf, b)
			} else {
				// Too long to be OSC 133; abort until next ESC
				p.buf = p.buf[:0]
				p.state = 0
			}
		case 3:
			if b == '\\' { // ST terminator (ESC \)
				p.handlePayload(string(p.buf))
				p.buf = p.buf[:0]
				p.state = 0
			} else {
				p.buf = p.buf[:0]
				p.state = 0
			}
		}
	}
}

func (p *OSC133Parser) handlePayload(payload string) {
	// Standard OSC 133;D[;<exit_code>] (FinalTerm / iTerm2 / Kitty / bash / zsh)
	if strings.HasPrefix(payload, "133;D") {
		exitCode := 0
		rest := strings.TrimPrefix(payload, "133;D")
		if strings.HasPrefix(rest, ";") {
			parts := strings.Split(rest[1:], ";")
			if len(parts) > 0 && parts[0] != "" {
				if code, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil {
					exitCode = code
				}
			}
		}
		p.onCommandDone(exitCode)
		return
	}

	// VTE / Debian 13 shell integration: OSC 666;vte.shell.postexec=<exit_code>
	if strings.HasPrefix(payload, "666;vte.shell.postexec=") {
		rawCode := strings.TrimPrefix(payload, "666;vte.shell.postexec=")
		if idx := strings.IndexByte(rawCode, ';'); idx >= 0 {
			rawCode = rawCode[:idx]
		}
		exitCode := 0
		if code, err := strconv.Atoi(strings.TrimSpace(rawCode)); err == nil {
			exitCode = code
		}
		p.onCommandDone(exitCode)
	}
}
