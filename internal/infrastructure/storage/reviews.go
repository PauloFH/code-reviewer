package storage

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/paulofh/code-reviewer/internal/domain"
)

func (r *Repository) ClaimReview(clientName, projectRef string, mrIID, mrID int64, username string) (bool, error) {
	result, err := r.db.Exec(`
		INSERT INTO reviewed_merge_requests
			(client_name, project_ref, mr_iid, mr_id, reviewed_user, reviewed_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (client_name, project_ref, mr_iid, reviewed_user) DO NOTHING`,
		clientName, projectRef, mrIID, mrID, username, now(),
	)
	if err != nil {
		return false, fmt.Errorf("claiming review: %w", err)
	}
	claimed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking review claim: %w", err)
	}
	return claimed == 1, nil
}

func (r *Repository) GetReviewHistory(clientName, projectRef string, mrIID int64, username string) (*domain.ReviewHistory, error) {
	var history domain.ReviewHistory
	err := r.db.QueryRow(`SELECT review_head_sha, review_body FROM reviewed_merge_requests WHERE client_name=$1 AND project_ref=$2 AND mr_iid=$3 AND reviewed_user=$4`,
		clientName, projectRef, mrIID, username).Scan(&history.HeadSHA, &history.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting review history: %w", err)
	}
	if history.Body == "" {
		return nil, nil
	}
	return &history, nil
}

func (r *Repository) CompleteReview(clientName, projectRef string, mrIID int64, username, headSHA, body string) error {
	_, err := r.db.Exec(`UPDATE reviewed_merge_requests SET review_head_sha=$1, review_body=$2 WHERE client_name=$3 AND project_ref=$4 AND mr_iid=$5 AND reviewed_user=$6`,
		headSHA, body, clientName, projectRef, mrIID, username)
	if err != nil {
		return fmt.Errorf("saving review history: %w", err)
	}
	return nil
}

func (r *Repository) ClearReview(clientName, projectRef string, mrIID int64) error {
	_, err := r.db.Exec(`DELETE FROM reviewed_merge_requests WHERE client_name=$1 AND project_ref=$2 AND mr_iid=$3`,
		clientName, projectRef, mrIID)
	if err != nil {
		return fmt.Errorf("clearing review: %w", err)
	}
	return nil
}
