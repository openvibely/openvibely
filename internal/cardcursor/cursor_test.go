package cardcursor

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/stretchr/testify/require"
)

func TestMultipleSourcesAdvanceOnlyDisplayedCards(t *testing.T) {
	for _, order := range []string{"name_asc", "name_desc", "updated_desc", "updated_asc"} {
		t.Run(order, func(t *testing.T) {
			sources := map[string][]models.AutomationCard{}
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for si, source := range []string{"", "0123456789abcdef", "fedcba9876543210"} {
				for i := 0; i < 105; i++ {
					id := fmt.Sprintf("%032x", i+1)
					if source != "" {
						id = remoteid.ID(source, id)
					}
					// Remote 1 dominates ascending names, including equal-name ties.
					name := fmt.Sprintf("%c%03d", 'B'+si, i/2)
					if si == 1 {
						name = fmt.Sprintf("A%03d", i/2)
					}
					sources[source] = append(sources[source], models.AutomationCard{Automation: models.Automation{ID: id, Name: name, UpdatedAt: now.Add(time.Duration(i/2) * time.Second)}})
				}
			}
			terms := Terms("automations", order)
			var expected []models.AutomationCard
			for source, rows := range sources {
				sort.Slice(rows, func(i, j int) bool {
					_, a := RowKey(rows[i], terms)
					_, b := RowKey(rows[j], terms)
					return Compare(a, b, terms) < 0
				})
				sources[source] = rows
				expected = append(expected, rows...)
			}
			sort.Slice(expected, func(i, j int) bool {
				as, a := RowKey(expected[i], terms)
				bs, b := RowKey(expected[j], terms)
				if c := Compare(a, b, terms); c != 0 {
					return c < 0
				}
				return as < bs
			})
			token := ""
			var got []models.AutomationCard
			for n := 0; n < 30; n++ {
				state := New("automations", order, "search/sort/project", token)
				require.NoError(t, state.Err)
				var candidates []models.AutomationCard
				for source, rows := range sources {
					after := state.Token.Sources[source]
					count := 0
					for _, row := range rows {
						_, key := RowKey(row, terms)
						if len(after) > 0 && Compare(key, after, terms) <= 0 {
							continue
						}
						candidates = append(candidates, row)
						count++
						if count == 21 {
							break
						}
					}
					if _, ok := state.Token.Sources[source]; !ok {
						state.Token.Sources[source] = nil
					}
				}
				ctx := With(context.Background(), state)
				page, more, err := Finish(ctx, candidates, 20)
				require.NoError(t, err)
				got = append(got, page...)
				if n == 0 && order == "name_asc" {
					require.Empty(t, state.Token.Sources[""])
					require.Empty(t, state.Token.Sources["fedcba9876543210"])
				}
				token = Encoded(ctx)
				if !more {
					break
				}
			}
			require.Equal(t, expected, got)
		})
	}
}
func TestSkillsWithSameHandleAcrossProjectsContinue(t *testing.T) {
	type skillCard struct {
		ProjectID, Name, Scope, Source, Handle string
	}
	cards := []skillCard{
		{ProjectID: "project1", Name: "Backup", Scope: "project", Source: "project", Handle: "backup"},
		{ProjectID: "project2", Name: "Backup", Scope: "project", Source: "project", Handle: "backup"},
		{ProjectID: remoteid.ID("0123456789abcdef", "project1"), Name: "Backup", Scope: "project", Source: "project", Handle: "backup"},
		{ProjectID: remoteid.ID("fedcba9876543210", "project1"), Name: "Backup", Scope: "project", Source: "project", Handle: "backup"},
		{Name: "Backup", Scope: "global", Source: "global", Handle: "backup"},
	}
	for _, order := range []string{"name_asc", "name_desc", "scope", "source"} {
		t.Run(order, func(t *testing.T) {
			var got []skillCard
			token := ""
			for i := 0; i < len(cards); i++ {
				ctx := With(context.Background(), New("skills", order, "all projects", token))
				page, more, err := Finish(ctx, append([]skillCard(nil), cards...), 1)
				require.NoError(t, err)
				require.Len(t, page, 1, "each remaining skill must be reachable")
				got = append(got, page...)
				require.Equal(t, i < len(cards)-1, more)
				token = Encoded(ctx)
			}
			require.ElementsMatch(t, cards, got)
		})
	}
}

func TestCursorValidationAndScope(t *testing.T) {
	s := New("models", "name_asc", "project 1", "")
	s.Token.Sources[""] = Key{"name", "Name", "id"}
	s.Token.Sources["0123456789abcdef"] = nil
	token := Encoded(With(context.Background(), s))
	require.NoError(t, New("models", "name_asc", "project 1", token).Err)
	require.ErrorIs(t, New("models", "name_asc", "project 2", token).Err, ErrInvalid)
	require.ErrorIs(t, New("models", "name_asc", "project 1", "not a token").Err, ErrInvalid)
	require.Equal(t, "Éclair", Fold("ÉCLAIR"), "match SQLite's ASCII-only NOCASE")
}

func TestFinishComputesRowKeyOncePerInputRow(t *testing.T) {
	type card struct {
		ID   string
		Name string
	}
	rows := []card{
		{ID: "00000000000000000000000000000003", Name: "Charlie"},
		{ID: "00000000000000000000000000000001", Name: "Alpha"},
		{ID: "00000000000000000000000000000002", Name: "Bravo"},
	}
	state := New("models", "name_asc", "counting", "")
	ctx := With(context.Background(), state)
	calls := 0
	page, more, err := finishWithRowKey(ctx, rows, 2, func(row any, terms []Term) (string, Key) {
		calls++
		return RowKey(row, terms)
	})
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.True(t, more)
	require.Equal(t, len(rows), calls)
}

func TestFinishPreservesStableOrderForEqualKeys(t *testing.T) {
	type card struct {
		ID      string
		Name    string
		Ordinal int
	}
	rows := []card{
		{ID: "same-id", Name: "Same", Ordinal: 1},
		{ID: "same-id", Name: "Same", Ordinal: 2},
		{ID: "same-id", Name: "Same", Ordinal: 3},
	}
	ctx := With(context.Background(), New("models", "name_asc", "stable", ""))
	page, more, err := Finish(ctx, rows, len(rows))
	require.NoError(t, err)
	require.False(t, more)
	require.Equal(t, []int{1, 2, 3}, []int{page[0].Ordinal, page[1].Ordinal, page[2].Ordinal})
}

type cursorParityCard struct {
	ID, Name, ProjectID, Scope, Handle, Source, Provider, Severity string
	IsRead                                                         bool
	CreatedAt, UpdatedAt                                            time.Time
}

func referenceFinish[T any](ctx context.Context, rows []T, limit int) ([]T, bool, error) {
	s := From(ctx)
	if s == nil {
		return rows, false, ErrInvalid
	}
	if s.Err != nil {
		return nil, false, s.Err
	}
	terms := Terms(s.Kind, s.Sort)
	for _, key := range s.Token.Sources {
		if len(key) != 0 && len(key) != len(terms) {
			return nil, false, ErrInvalid
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		as, a := RowKey(rows[i], terms)
		bs, b := RowKey(rows[j], terms)
		if c := Compare(a, b, terms); c != 0 {
			return c < 0
		}
		return as < bs
	})
	kept := rows[:0]
	for _, row := range rows {
		source, key := RowKey(row, terms)
		after := s.Token.Sources[source]
		if len(after) == 0 || Compare(key, after, terms) > 0 {
			kept = append(kept, row)
		}
	}
	more := len(kept) > limit
	if more {
		kept = kept[:limit]
	}
	for _, row := range kept {
		source, key := RowKey(row, terms)
		s.Token.Sources[source] = key
	}
	return kept, more, nil
}

func TestFinishMatchesPreviousPaginationForEveryTermsOrder(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	rows := []cursorParityCard{
		{ID: "00000000000000000000000000000005", Name: "Éclair", ProjectID: "p1", Scope: "project", Handle: "eclair", Source: "project", Provider: "zeta", Severity: "warning", IsRead: true, CreatedAt: base.Add(5 * time.Hour), UpdatedAt: base.Add(5 * time.Minute)},
		{ID: "00000000000000000000000000000002", Name: "alpha", ProjectID: "p2", Scope: "global", Handle: "alpha", Source: "global", Provider: "Alpha", Severity: "error", IsRead: false, CreatedAt: base.Add(2 * time.Hour), UpdatedAt: base.Add(2 * time.Minute)},
		{ID: remoteid.ID("0123456789abcdef", "00000000000000000000000000000004"), Name: "Bravo", ProjectID: "p3", Scope: "project", Handle: "bravo", Source: "remote", Provider: "beta", Severity: "info", IsRead: true, CreatedAt: base.Add(4 * time.Hour), UpdatedAt: base.Add(4 * time.Minute)},
		{ID: remoteid.ID("fedcba9876543210", "00000000000000000000000000000001"), Name: "alpha", ProjectID: "p4", Scope: "project", Handle: "alpha", Source: "remote", Provider: "gamma", Severity: "warning", IsRead: false, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Minute)},
		{ID: "00000000000000000000000000000003", Name: "Delta", ProjectID: "p5", Scope: "global", Handle: "delta", Source: "global", Provider: "delta", Severity: "error", IsRead: true, CreatedAt: base.Add(3 * time.Hour), UpdatedAt: base.Add(3 * time.Minute)},
	}
	cases := []struct{ kind, order string }{
		{"alerts", "newest"}, {"alerts", "oldest"}, {"alerts", "severity"}, {"alerts", "unread_first"},
		{"automations", "name_asc"}, {"automations", "name_desc"}, {"automations", "updated_desc"}, {"automations", "updated_asc"}, {"automations", "created_desc"},
		{"agents", "name_asc"}, {"agents", "name_desc"}, {"agents", "updated_desc"}, {"agents", "updated_asc"}, {"agents", "created_desc"},
		{"models", "name_asc"}, {"models", "name_desc"}, {"models", "provider"},
		{"skills", "name_asc"}, {"skills", "name_desc"}, {"skills", "scope"}, {"skills", "source"},
	}
	for _, tc := range cases {
		t.Run(tc.kind+"/"+tc.order, func(t *testing.T) {
			var actualRows, expectedRows []cursorParityCard
			actualRows = append(actualRows, baseRows(rows)...)
			expectedRows = append(expectedRows, baseRows(rows)...)
			actualState := New(tc.kind, tc.order, "parity-scope", "")
			expectedState := New(tc.kind, tc.order, "parity-scope", "")
			actualCtx := With(context.Background(), actualState)
			expectedCtx := With(context.Background(), expectedState)

			actualPage, actualMore, actualErr := Finish(actualCtx, actualRows, 2)
			expectedPage, expectedMore, expectedErr := referenceFinish(expectedCtx, expectedRows, 2)
			require.NoError(t, actualErr)
			require.NoError(t, expectedErr)
			require.Equal(t, expectedPage, actualPage)
			require.Equal(t, expectedMore, actualMore)
			require.Equal(t, Encoded(expectedCtx), Encoded(actualCtx))

			actualState = New(tc.kind, tc.order, "parity-scope", Encoded(actualCtx))
			expectedState = New(tc.kind, tc.order, "parity-scope", Encoded(expectedCtx))
			actualCtx = With(context.Background(), actualState)
			expectedCtx = With(context.Background(), expectedState)
			actualRows = append(actualRows[:0], baseRows(rows)...)
			expectedRows = append(expectedRows[:0], baseRows(rows)...)
			actualPage, actualMore, actualErr = Finish(actualCtx, actualRows, 2)
			expectedPage, expectedMore, expectedErr = referenceFinish(expectedCtx, expectedRows, 2)
			require.NoError(t, actualErr)
			require.NoError(t, expectedErr)
			require.Equal(t, expectedPage, actualPage)
			require.Equal(t, expectedMore, actualMore)
			require.Equal(t, Encoded(expectedCtx), Encoded(actualCtx))
		})
	}
}

func baseRows(rows []cursorParityCard) []cursorParityCard {
	return append([]cursorParityCard(nil), rows...)
}
