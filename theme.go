package main

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Palette shared by the app chrome and the Home dashboard. lipgloss downsamples
// these to the terminal's color profile.
var (
	colBlue     = lipgloss.Color("#7AA2F7")
	colGold     = lipgloss.Color("#E0AF68")
	colGreen    = lipgloss.Color("#7DCB6B")
	colRed      = lipgloss.Color("#EF7A6D")
	colText     = lipgloss.Color("#C0C5CE")
	colBright   = lipgloss.Color("#E6E9EF")
	colDim      = lipgloss.Color("#7F8490")
	colBorder   = lipgloss.Color("#4A4F5C")
	colTrack    = lipgloss.Color("#3B404C")
	colHeaderBg = lipgloss.Color("#1E2230")
	colSelectBg = lipgloss.Color("#2A3040")
	colTabFg    = lipgloss.Color("#11141C")
)

var (
	stBright = lipgloss.NewStyle().Foreground(colBright)
	stText   = lipgloss.NewStyle().Foreground(colText)
	stDim    = lipgloss.NewStyle().Foreground(colDim)
	stKey    = lipgloss.NewStyle().Bold(true).Foreground(colBright)
)

// fg is a shorthand for a plain foreground style
func fg(c lipgloss.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

// renderBox draws a rounded box of the given outer width with its title set
// into the top border ("╭─ Title ───╮"). Body lines are padded to minLines
// and truncated to fit.
func renderBox(title string, lines []string, width, minLines int, border, titleColor lipgloss.Color) string {
	if width < 8 {
		width = 8
	}
	inner := width - 4
	bs := fg(border)
	ts := lipgloss.NewStyle().Bold(true).Foreground(titleColor)

	title = ansi.Truncate(title, width-6, "…")
	dashes := width - 5 - lipgloss.Width(title)
	if dashes < 0 {
		dashes = 0
	}

	var b strings.Builder
	b.WriteString(bs.Render("╭─ ") + ts.Render(title) + bs.Render(" "+strings.Repeat("─", dashes)+"╮"))
	for len(lines) < minLines {
		lines = append(lines, "")
	}
	for _, l := range lines {
		l = ansi.Truncate(l, inner, "…")
		pad := inner - lipgloss.Width(l)
		b.WriteString("\n" + bs.Render("│ ") + l + strings.Repeat(" ", pad) + bs.Render(" │"))
	}
	b.WriteString("\n" + bs.Render("╰"+strings.Repeat("─", width-2)+"╯"))
	return b.String()
}

// renderMeter draws a horizontal bar of width cells, frac of it filled
func renderMeter(frac float64, width int, fill lipgloss.Color) string {
	if width <= 0 {
		return ""
	}
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	n := int(frac*float64(width) + 0.5)
	if n == 0 && frac > 0 {
		n = 1
	}
	return fg(fill).Render(strings.Repeat("█", n)) + fg(colTrack).Render(strings.Repeat("░", width-n))
}
