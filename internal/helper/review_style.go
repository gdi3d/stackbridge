package helper

import (
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

const (
	reviewAccent   = "1;36"
	reviewWarning  = "1;33"
	reviewPositive = "1;32"
	reviewNegative = "1;31"
)

type reviewStyle struct {
	color bool
	width int
}

type reviewOption struct {
	key, label, tone string
}

func terminalReviewStyle(out io.Writer) reviewStyle {
	style := reviewStyle{width: 80}
	if terminal, ok := out.(*os.File); ok && term.IsTerminal(int(terminal.Fd())) {
		style.color = os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
		if columns, _, err := term.GetSize(int(terminal.Fd())); err == nil && columns > 0 {
			style.width = columns
		}
	}
	return style
}

func (s reviewStyle) paint(tone, text string) string {
	if !s.color {
		return text
	}
	return "\x1b[" + tone + "m" + text + "\x1b[0m"
}

func (s reviewStyle) prompt(out io.Writer, options ...reviewOption) error {
	var text strings.Builder
	column := 0
	for _, option := range options {
		labelWidth := utf8.RuneCountInString(option.key) + utf8.RuneCountInString(option.label) + 3
		if column > 0 {
			if column+2+labelWidth > s.width {
				text.WriteByte('\n')
				column = 0
			} else {
				text.WriteString("  ")
				column += 2
			}
		}
		text.WriteString(s.paint(option.tone, "["+option.key+"]"))
		text.WriteByte(' ')
		text.WriteString(option.label)
		column += labelWidth
	}
	text.WriteString("\n> ")
	_, err := io.WriteString(out, text.String())
	return err
}
