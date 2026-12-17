package storage

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paulofh/code-reviewer/internal/domain"
)

// Two processes booting on an empty database (a deploy overlapping the old
// pod) must not both apply the baseline.
func TestConcurrentOpenMigratesOnce(t *testing.T) {
	db := newTestSchemaURL(t)
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = openAt(t, db, testEncKey) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
	}
	repo := newTestRepoAt(t, db)
	var applied int
	if err := repo.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != len(migrations) {
		t.Fatalf("schema_migrations has %d rows, want %d", applied, len(migrations))
	}
	if list, _ := repo.Prompts().List(); len(list) != 1 {
		t.Fatalf("default prompt seeded %d times, want once", len(list))
	}
}

// With a connection pool, two admins removing the two supers at the same time
// must leave one of them.
func TestConcurrentWritesKeepASuper(t *testing.T) {
	repo := newTestRepo(t)
	for round := range 10 {
		a, err := repo.CreateUser(domain.User{Username: "a" + string(rune('0'+round)), Password: "h", Role: domain.RoleSuper})
		if err != nil {
			t.Fatal(err)
		}
		b, err := repo.CreateUser(domain.User{Username: "b" + string(rune('0'+round)), Password: "h", Role: domain.RoleSuper})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() { _ = repo.DeleteUser(a.ID) })
		wg.Go(func() {
			_, _ = repo.UpdateUser(b.ID, domain.User{Username: b.Username, Role: domain.RolePadrao})
		})
		wg.Wait()

		var supers int
		if err := repo.db.QueryRow(`SELECT COUNT(*) FROM users WHERE role='super'`).Scan(&supers); err != nil {
			t.Fatal(err)
		}
		if supers != 1 {
			t.Fatalf("round %d: %d supers left, want 1", round, supers)
		}
		// Next round starts from no super: drop the survivor and the demoted one.
		if _, err := repo.db.Exec(`DELETE FROM users`); err != nil {
			t.Fatal(err)
		}
	}
}

// The cluster's Postgres runs in America/Sao_Paulo; days and timestamps must
// still be UTC, as they were with SQLite.
func TestDailyCostsUseTheUTCDay(t *testing.T) {
	repo := newTestRepo(t)
	// One connection in São Paulo time: grouping by the session's date would
	// put the event on the previous day, so only an explicit UTC day passes.
	repo.db.SetMaxOpenConns(1)
	if _, err := repo.db.Exec(`SET timezone = 'America/Sao_Paulo'`); err != nil {
		t.Fatal(err)
	}
	y := time.Now().UTC().AddDate(0, 0, -1)
	// 00:30 UTC is still the previous day in São Paulo.
	at := time.Date(y.Year(), y.Month(), y.Day(), 0, 30, 0, 0, time.UTC)
	saveEvents(t, repo, domain.ReviewEvent{ClientName: "c", CostUSD: 2, ReviewedAt: at})

	points, err := repo.GetDailyCosts("", 7)
	if err != nil {
		t.Fatalf("GetDailyCosts: %v", err)
	}
	if want := at.Format("2006-01-02"); len(points) != 1 || points[0].Date != want || points[0].Reviews != 1 || points[0].CostUSD != 2 {
		t.Fatalf("daily costs = %+v, want one point on %s", points, want)
	}
	events, err := repo.ListEvents(domain.ReviewEventFilter{})
	if err != nil || len(events) != 1 {
		t.Fatalf("ListEvents: %+v %v", events, err)
	}
	if got := events[0].ReviewedAt; got.Location() != time.UTC || !got.Equal(at) {
		t.Fatalf("reviewed_at = %v, want %v in UTC", got, at)
	}
}

func TestEventSearchIgnoresCaseAndKeepsBigIDs(t *testing.T) {
	repo := newTestRepo(t)
	const bigID = int64(3_000_000_000) // GitHub ids are past int32
	saveEvents(t, repo,
		domain.ReviewEvent{ClientName: "c", MRTitle: "Fix Login", MRIID: bigID, MRID: bigID},
		domain.ReviewEvent{ClientName: "c", MRTitle: "outra coisa"},
	)
	events, err := repo.ListEvents(domain.ReviewEventFilter{Search: "fix login"})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 1 || events[0].MRTitle != "Fix Login" || events[0].MRID != bigID || events[0].MRIID != bigID {
		t.Fatalf("search = %+v, want the Fix Login event with its ids", events)
	}
	if n, _ := repo.CountEvents(domain.ReviewEventFilter{Search: "FIX"}); n != 1 {
		t.Fatalf("CountEvents(FIX) = %d, want 1", n)
	}
}

func TestClaimReviewIsOncePerMRAndUser(t *testing.T) {
	repo := newTestRepo(t)
	for i, want := range []bool{true, false} {
		claimed, err := repo.ClaimReview("c", "p", 7, 70, "bot")
		if err != nil || claimed != want {
			t.Fatalf("claim #%d = %v %v, want %v", i, claimed, err, want)
		}
	}
	if claimed, _ := repo.ClaimReview("c", "p", 7, 70, "outro"); !claimed {
		t.Fatal("another watched user must get its own claim")
	}
	if err := repo.ClearReview("c", "p", 7); err != nil {
		t.Fatal(err)
	}
	if claimed, _ := repo.ClaimReview("c", "p", 7, 70, "bot"); !claimed {
		t.Fatal("ClearReview must free the claim")
	}
}

func TestOpenRejectsBadURLWithoutLeakingPassword(t *testing.T) {
	old := connectWait
	connectWait = 2 * time.Second
	t.Cleanup(func() { connectWait = old })
	start := time.Now()
	_, err := Open("postgres://u:segredo@127.0.0.1:1/db?connect_timeout=1", testEncKey)
	if err == nil {
		t.Fatal("Open on a closed port must fail")
	}
	// It keeps trying for connectWait (a new pod's network takes a moment), then gives up.
	if waited := time.Since(start); waited < connectWait || waited > connectWait+10*time.Second {
		t.Fatalf("Open gave up after %v, want about %v", waited, connectWait)
	}
	if strings.Contains(err.Error(), "segredo") {
		t.Fatalf("error leaks the password: %q", err)
	}
}
