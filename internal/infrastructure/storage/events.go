package storage

import (
	"fmt"
	"strings"
	"time"

	"github.com/paulofh/code-reviewer/internal/domain"
)

const defaultEventsPageSize = 50

func (r *Repository) SaveEvent(e domain.ReviewEvent) error {
	if e.ReviewedAt.IsZero() {
		e.ReviewedAt = now()
	}
	var errMsg any
	if e.ErrorMessage != "" {
		errMsg = e.ErrorMessage
	}
	_, err := r.db.Exec(`
		INSERT INTO review_events
			(client_name,project_ref,mr_iid,mr_id,mr_title,mr_url,author_username,
			 prompt_tokens,completion_tokens,total_tokens,cost_usd,duration_ms,
			 status,error_message,reviewed_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		e.ClientName, e.ProjectRef, e.MRIID, e.MRID, e.MRTitle, e.MRURL, e.AuthorUsername,
		e.PromptTokens, e.CompletionTokens, e.TotalTokens, e.CostUSD, e.DurationMS,
		e.Status, errMsg, e.ReviewedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("saving review event: %w", err)
	}
	return nil
}

// PurgeEventsBefore apaga o histórico de revisões (autor, título e URL do MR) mais antigo que cutoff
// e esvazia o texto guardado das revisões antigas, cumprindo o prazo da política de privacidade.
// A claim em si fica: apagá-la permitiria revisar o mesmo MR de novo.
// O Postgres não zera o que apaga: o autovacuum libera o espaço, e o WAL e os backups do cluster
// guardam a versão antiga por até 14 dias (ver docs/deployment.md, "Retenção").
func (r *Repository) PurgeEventsBefore(cutoff time.Time) (int64, error) {
	if _, err := r.db.Exec(`UPDATE reviewed_merge_requests SET review_body='' WHERE reviewed_at < $1 AND review_body <> ''`, cutoff.UTC()); err != nil {
		return 0, fmt.Errorf("clearing old review bodies: %w", err)
	}
	res, err := r.db.Exec(`DELETE FROM review_events WHERE reviewed_at < $1`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("purging review events: %w", err)
	}
	return res.RowsAffected()
}

func (r *Repository) ListEvents(f domain.ReviewEventFilter) ([]domain.ReviewEvent, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultEventsPageSize
	}
	// O SQLite tratava OFFSET negativo como 0; o Postgres recusa.
	offset := max(f.Offset, 0)
	var p params
	where := eventWhere(&p, f)
	rows, err := r.db.Query(
		`SELECT id,client_name,project_ref,mr_iid,COALESCE(mr_id,0),mr_title,mr_url,author_username,
		        prompt_tokens,completion_tokens,total_tokens,cost_usd,duration_ms,
		        status,COALESCE(error_message,''),reviewed_at
		 FROM review_events `+where+` ORDER BY reviewed_at DESC LIMIT `+p.add(limit)+` OFFSET `+p.add(offset),
		p.args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing events: %w", err)
	}
	defer rows.Close()

	var out []domain.ReviewEvent
	for rows.Next() {
		var e domain.ReviewEvent
		if err := rows.Scan(
			&e.ID, &e.ClientName, &e.ProjectRef, &e.MRIID, &e.MRID,
			&e.MRTitle, &e.MRURL, &e.AuthorUsername,
			&e.PromptTokens, &e.CompletionTokens, &e.TotalTokens,
			&e.CostUSD, &e.DurationMS, &e.Status, &e.ErrorMessage, &e.ReviewedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *Repository) CountEvents(f domain.ReviewEventFilter) (int64, error) {
	var p params
	where := eventWhere(&p, f)
	var n int64
	err := r.db.QueryRow(`SELECT COUNT(*) FROM review_events `+where, p.args...).Scan(&n)
	return n, err
}

func (r *Repository) GetStats(f domain.ReviewEventFilter) (*domain.ReviewStats, error) {
	f.Status = domain.ReviewStatusSuccess
	stats := &domain.ReviewStats{}

	// SUM(bigint) is numeric in Postgres: cast back so it scans into the int fields.
	var p params
	where := eventWhere(&p, f)
	if err := r.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(total_tokens),0)::bigint, COALESCE(SUM(cost_usd),0) FROM review_events `+where, p.args...).
		Scan(&stats.TotalReviews, &stats.TotalTokens, &stats.TotalCostUSD); err != nil {
		return nil, fmt.Errorf("stats totals: %w", err)
	}

	var p30 params
	where30 := eventWhere(&p30, f)
	if err := r.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(cost_usd),0) FROM review_events `+where30+` AND reviewed_at >= `+p30.add(now().AddDate(0, 0, -30)), p30.args...).
		Scan(&stats.ReviewsLast30d, &stats.CostLast30d); err != nil {
		return nil, fmt.Errorf("stats last 30 days: %w", err)
	}

	rows, err := r.db.Query(`SELECT client_name, COUNT(*), COALESCE(SUM(total_tokens),0)::bigint, COALESCE(SUM(cost_usd),0)
		FROM review_events `+where+` GROUP BY client_name ORDER BY client_name`, p.args...)
	if err != nil {
		return nil, fmt.Errorf("stats by client: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cs domain.ClientStat
		if err := rows.Scan(&cs.ClientName, &cs.ReviewCount, &cs.TotalTokens, &cs.TotalCostUSD); err != nil {
			return nil, err
		}
		stats.ByClient = append(stats.ByClient, cs)
	}
	return stats, rows.Err()
}

func (r *Repository) GetDailyCosts(clientName string, days int) ([]domain.DailyCostPoint, error) {
	f := domain.ReviewEventFilter{ClientName: clientName, Status: domain.ReviewStatusSuccess, Since: now().AddDate(0, 0, -days), Until: now()}
	var p params
	where := eventWhere(&p, f)
	// The day is the UTC one, whatever the server's timezone.
	rows, err := r.db.Query(`SELECT to_char(reviewed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day, COALESCE(SUM(cost_usd),0), COUNT(*)
		FROM review_events `+where+` GROUP BY day ORDER BY day ASC`, p.args...)
	if err != nil {
		return nil, fmt.Errorf("daily costs: %w", err)
	}
	defer rows.Close()

	var out []domain.DailyCostPoint
	for rows.Next() {
		var pt domain.DailyCostPoint
		if err := rows.Scan(&pt.Date, &pt.CostUSD, &pt.Reviews); err != nil {
			return nil, err
		}
		out = append(out, pt)
	}
	return out, rows.Err()
}

// eventWhere builds the WHERE clause shared by every event query, binding
// every value through p.
func eventWhere(p *params, f domain.ReviewEventFilter) string {
	clauses := []string{"TRUE"}
	if f.ClientName != "" {
		clauses = append(clauses, "client_name="+p.add(f.ClientName))
	}
	if f.Status != "" {
		clauses = append(clauses, "status="+p.add(string(f.Status)))
	}
	if f.Search != "" {
		// ILIKE: the SQLite LIKE this replaces ignored case.
		like := p.add("%" + f.Search + "%")
		clauses = append(clauses, "(mr_title ILIKE "+like+" OR author_username ILIKE "+like+" OR project_ref ILIKE "+like+")")
	}
	if !f.Since.IsZero() {
		clauses = append(clauses, "reviewed_at >= "+p.add(f.Since.UTC()))
	}
	if !f.Until.IsZero() {
		clauses = append(clauses, "reviewed_at <= "+p.add(f.Until.UTC()))
	}
	return "WHERE " + strings.Join(clauses, " AND ")
}
