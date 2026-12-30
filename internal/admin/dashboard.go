package admin

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	signupDays = 30 // shown on the dashboard, today included

	// Reaching these shows a warning on the dashboard.
	emailWarningPercent = 80
	wrongCodeWarning    = 20 // in the last hour
)

// dayCount is how many of something there were on one UTC day.
type dayCount struct {
	Day   time.Time
	Count int
}

func (d dayCount) Label() string { return d.Day.Format("2 Jan") }

// signups returns new accounts per UTC day, oldest first, including days
// without any. Accounts deleted since are not counted, as nothing is left of
// them.
func (h *Handler) signups(ctx context.Context) ([]dayCount, error) {
	rows, err := h.db.Query(ctx, `WITH today AS (SELECT date_trunc('day', now() AT TIME ZONE 'UTC') AS start),
		days AS (SELECT start - n * interval '1 day' AS day FROM today, generate_series(0, $1::int - 1) n)
		SELECT day, count(u.id)::int
		FROM days LEFT JOIN users u ON u.created_at >= day AT TIME ZONE 'UTC'
			AND u.created_at < (day + interval '1 day') AT TIME ZONE 'UTC'
		GROUP BY day ORDER BY day`, signupDays)
	if err != nil {
		return nil, fmt.Errorf("count sign-ups: %w", err)
	}
	days, err := pgx.CollectRows(rows, pgx.RowToStructByPos[dayCount])
	if err != nil {
		return nil, fmt.Errorf("count sign-ups: %w", err)
	}
	return days, nil
}

// Sizes in the chart's own units. The page scales it to fit.
const (
	chartHeight = 120
	barMax      = 112 // leaves some room above the highest bar
	barSlot     = 20
	barWidth    = 14
	barRadius   = 3
)

// chart is a bar chart with one bar per day, drawn by the dashboard template.
type chart struct {
	Total, Max    int
	Width, Height int
	Bars          []bar
}

type bar struct {
	dayCount
	Slot   int    // left edge of the day's full-height area
	Height int    // zero for a day without any
	Path   string // the bar's outline, rounded at the top
}

func (chart) SlotWidth() int { return barSlot }

func newChart(days []dayCount) chart {
	c := chart{Width: len(days) * barSlot, Height: chartHeight}
	for _, d := range days {
		c.Total += d.Count
		c.Max = max(c.Max, d.Count)
	}
	for i, d := range days {
		b := bar{dayCount: d, Slot: i * barSlot}
		if d.Count > 0 {
			b.Height = max(barRadius, d.Count*barMax/c.Max)
			b.Path = fmt.Sprintf("M%d %dv-%da%[4]d %[4]d 0 0 1 %[4]d -%[4]dh%[5]da%[4]d %[4]d 0 0 1 %[4]d %[4]dv%[3]dz",
				b.Slot+(barSlot-barWidth)/2, chartHeight, b.Height-barRadius, barRadius, barWidth-2*barRadius)
		}
		c.Bars = append(c.Bars, b)
	}
	return c
}

// warnings says what on the dashboard needs attention. A limit of zero means
// that the daily email limit is not known.
func warnings(s dashboardStats, emailLimit int) []string {
	var list []string
	sent := s.EmailsTodayApp + s.EmailsTodayAdmin
	switch {
	case emailLimit <= 0:
	case sent >= emailLimit:
		list = append(list, fmt.Sprintf("The daily email limit is reached (%d of %d). Users get no codes until midnight UTC.", sent, emailLimit))
	case sent*100 >= emailLimit*emailWarningPercent:
		list = append(list, fmt.Sprintf("%d of %d emails used today. At the limit, users get no codes until midnight UTC.", sent, emailLimit))
	}
	if s.OTPAwayMisses1h >= wrongCodeWarning {
		list = append(list, fmt.Sprintf("%d wrong emailed-code attempts from other networks in the last hour. Someone may be guessing codes.", s.OTPAwayMisses1h))
	}
	return list
}
