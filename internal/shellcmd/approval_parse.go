package shellcmd

import "strings"

// SplitPipeCommands splits on single pipe (|) but NOT on ||, &&, or ;.
func SplitPipeCommands(input string) []string {
	var commands []string
	var current strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	runes := []rune(input)

	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case escaped:
			current.WriteRune(r)
			escaped = false
		case inSingle:
			current.WriteRune(r)
			if r == '\'' {
				inSingle = false
			}
		case inDouble:
			current.WriteRune(r)
			switch r {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			}
		default:
			switch {
			case r == '\'':
				inSingle = true
				current.WriteRune(r)
			case r == '"':
				inDouble = true
				current.WriteRune(r)
			case r == '\\':
				escaped = true
				current.WriteRune(r)
			case r == '|' && i+1 < len(runes) && runes[i+1] == '|':
				// || is a sequential operator, preserve it
				current.WriteRune(r)
				current.WriteRune(runes[i+1])
				i++ // skip second |
			case r == '|':
				if s := strings.TrimSpace(current.String()); s != "" {
					commands = append(commands, s)
				}
				current.Reset()
			default:
				current.WriteRune(r)
			}
		}
	}
	if s := strings.TrimSpace(current.String()); s != "" {
		commands = append(commands, s)
	}
	return commands
}
