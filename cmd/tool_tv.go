package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// newTVTool creates the get_tv_news_schedule tool: it fetches the ARD (Das
// Erste) and ZDF program for the coming day and checks whether the late news
// editions heute-journal (ZDF) and tagesthemen (ARD) start within the
// configured window (default 21:30-22:00). lang is the brief language
// ("en"/"de") used for the fixed lines of the ready-made block.
func newTVTool(client *tvClient, lang string, logger *logrus.Logger) Tool {
	return Tool{
		Name: "get_tv_news_schedule",
		Description: "Fetch the TV program of ARD (Das Erste) and ZDF for the coming day and check whether the late news " +
			"editions heute-journal (ZDF) and tagesthemen (ARD) start early, within the configured evening window " +
			"(see the source description for the exact times). Returns each edition's channel, start and end time, " +
			"a verdict listing the editions that start within the window, and a ready-made <pre> block for the TV news " +
			"section that must be copied into the brief verbatim. Use this for the TV news section of the brief.",
		Parameters: json.RawMessage(`{"type": "object", "properties": {}}`),
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			now := client.now().In(client.location)
			day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, client.location)

			editions, missing, sourceErrs := client.lateNewsEditions(ctx, day)
			if sourceErrs["ARD"] != nil && sourceErrs["ZDF"] != nil {
				return "", fmt.Errorf("ARD: %v; ZDF: %v", sourceErrs["ARD"], sourceErrs["ZDF"])
			}
			return formatTVNewsSchedule(day, editions, missing, sourceErrs, client.windowStart, client.windowEnd, client.location, lang), nil
		},
	}
}

// formatTVNewsSchedule renders the late news editions and the window verdict
// as compact text for the agent, plus a ready-made <pre> block for the
// brief's TV news section (see formatTVNewsBlock). lang is the brief language
// ("en"/"de") for the block's fixed lines.
func formatTVNewsSchedule(day time.Time, editions []tvEdition, missing []string, sourceErrs map[string]error, windowStart, windowEnd int, loc *time.Location, lang string) string {
	window := tvWindowLabel(windowStart, windowEnd)

	var sb strings.Builder
	fmt.Fprintf(&sb, "Late TV news for %s %s (program of Das Erste and ZDF, times in %s):\n",
		day.Format("Mon"), day.Format("2006-01-02"), loc)

	for _, source := range []string{"ARD", "ZDF"} {
		if err := sourceErrs[source]; err != nil {
			fmt.Fprintf(&sb, "- %s: schedule unavailable (%v)\n", source, err)
		}
	}
	for _, e := range editions {
		verdict := "outside"
		if e.InWindow {
			verdict = "INSIDE"
		}
		fmt.Fprintf(&sb, "- %s %s: %s", e.Channel, e.Show, e.Start.Format("15:04"))
		if !e.End.IsZero() && e.End.After(e.Start) {
			fmt.Fprintf(&sb, "–%s", e.End.Format("15:04"))
		}
		fmt.Fprintf(&sb, " — %s the %s window\n", verdict, window)
	}
	for _, m := range missing {
		fmt.Fprintf(&sb, "- %s: not in the schedule for this day\n", m)
	}

	var inWindowEds []tvEdition
	for _, e := range editions {
		if e.InWindow {
			inWindowEds = append(inWindowEds, e)
		}
	}
	sort.Slice(inWindowEds, func(i, j int) bool {
		if !inWindowEds[i].Start.Equal(inWindowEds[j].Start) {
			return inWindowEds[i].Start.Before(inWindowEds[j].Start)
		}
		return inWindowEds[i].Show < inWindowEds[j].Show
	})
	inWindow := make([]string, 0, len(inWindowEds))
	for _, e := range inWindowEds {
		inWindow = append(inWindow, fmt.Sprintf("%s (%s) at %s", e.Show, e.Channel, e.Start.Format("15:04")))
	}
	switch len(inWindow) {
	case 0:
		fmt.Fprintf(&sb, "Verdict: no heute-journal or tagesthemen edition starts within the %s window.\n", window)
	case 1:
		fmt.Fprintf(&sb, "Verdict: %s starts within the %s window.\n", inWindow[0], window)
	default:
		fmt.Fprintf(&sb, "Verdict: %s start within the %s window.\n", strings.Join(inWindow, ", "), window)
	}
	fmt.Fprintf(&sb, "\nReady-made <pre> block for the TV news section — copy it into the brief verbatim, exactly as returned (tags and all lines included); do not reformat, shorten, translate or re-wrap it. It always has at least 5 lines so the Telegram app shows its copy controls:\n%s\n",
		formatTVNewsBlock(day, editions, sourceErrs, windowStart, windowEnd, loc, lang))
	return sb.String()
}

// tvShowSource maps each late news show to the source that carries it and the
// short channel name used in the block.
var tvShowSource = []struct {
	show    string
	source  string // key in sourceErrs
	channel string
}{
	{"heute journal", "ZDF", "ZDF"},
	{"tagesthemen", "ARD", "ARD"},
}

// tvBlockWords are the fixed, localizable lines of the ready-made TV block.
type tvBlockWords struct {
	header      string // block header line label
	window      string // window line label
	legend      string // ⏰ legend line
	notAiring   string // status line when the show does not air that day
	unavailable string // status line when the show's source failed
}

// tvBlockWordsFor returns the fixed block lines for the brief language.
func tvBlockWordsFor(lang string) tvBlockWords {
	if lang == "de" {
		return tvBlockWords{
			header:      "Spätnachrichten",
			window:      "Zeitfenster",
			legend:      "⏰ = beginnt im Zeitfenster",
			notAiring:   "entfällt heute",
			unavailable: "Programm nicht verfügbar",
		}
	}
	return tvBlockWords{
		header:      "Late news",
		window:      "Window",
		legend:      "⏰ = starts inside the window",
		notAiring:   "not scheduled today",
		unavailable: "schedule unavailable",
	}
}

// tvEditionTimeRange renders an edition's time range as "HH:MM–HH:MM", or
// just "HH:MM" when the end time is missing or not after the start.
func tvEditionTimeRange(e tvEdition) string {
	start := e.Start.Format("15:04")
	if !e.End.IsZero() && e.End.After(e.Start) {
		return start + "–" + e.End.Format("15:04")
	}
	return start
}

// tvShortChannel maps a channel name to the short form used in the block
// ("ARD (Das Erste)" -> "ARD").
func tvShortChannel(channel string) string {
	if strings.HasPrefix(channel, "ARD") {
		return "ARD"
	}
	return channel
}

// formatTVNewsBlock renders the ready-made <pre> block for the brief's TV
// news section. The block always has at least 5 lines — header, at least one
// line per show (its editions, or a status line when it does not air or its
// source failed), the window line and the ⏰ legend — because Telegram clients
// show their copy controls for <pre> blocks only when the block is a few lines
// tall (short blocks sometimes get no copy controls on Android). The chunker
// additionally never splits the block across two messages. lang is the brief
// language ("en"/"de") for the fixed lines.
func formatTVNewsBlock(day time.Time, editions []tvEdition, sourceErrs map[string]error, windowStart, windowEnd int, loc *time.Location, lang string) string {
	w := tvBlockWordsFor(lang)

	sorted := append([]tvEdition(nil), editions...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].Start.Equal(sorted[j].Start) {
			return sorted[i].Start.Before(sorted[j].Start)
		}
		return sorted[i].Show < sorted[j].Show
	})

	lines := []string{fmt.Sprintf("%s · %s · %s", w.header, day.Format("2006-01-02"), loc)}
	hasShow := map[string]bool{}
	for _, e := range sorted {
		hasShow[e.Show] = true
		line := fmt.Sprintf("%s · %s · %s", tvEditionTimeRange(e), tvShortChannel(e.Channel), e.Show)
		if e.InWindow {
			line += " ⏰"
		}
		lines = append(lines, line)
	}
	// Every show keeps at least one line so the block never gets short.
	for _, s := range tvShowSource {
		if hasShow[s.show] {
			continue
		}
		status := w.notAiring
		if sourceErrs[s.source] != nil {
			status = w.unavailable
		}
		lines = append(lines, fmt.Sprintf("%s · %s · %s", s.show, s.channel, status))
	}
	lines = append(lines, fmt.Sprintf("%s %s", w.window, tvWindowLabel(windowStart, windowEnd)))
	lines = append(lines, w.legend)

	return "<pre>" + strings.Join(lines, "\n") + "</pre>"
}
