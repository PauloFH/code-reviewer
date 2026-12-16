package storage

import (
	"errors"
	"fmt"

	"github.com/paulofh/code-reviewer/internal/domain"
)

const userSelect = `SELECT id, username, password, role, created_at, updated_at FROM users`

func scanUser(s scanner) (*domain.User, error) {
	var u domain.User
	if err := s.Scan(&u.ID, &u.Username, &u.Password, &u.Role, &u.CreatedAt, &u.UpdatedAt); err != nil {
		return nil, notFound(err)
	}
	return &u, nil
}

func (r *Repository) GetByUsername(username string) (*domain.User, error) {
	return scanUser(r.db.QueryRow(userSelect+` WHERE username=$1`, username))
}

func (r *Repository) GetByID(id int64) (*domain.User, error) {
	return scanUser(r.db.QueryRow(userSelect+` WHERE id=$1`, id))
}

func (r *Repository) ListUsers() ([]domain.User, error) {
	rows, err := r.db.Query(userSelect + ` ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()
	var out []domain.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (r *Repository) CreateUser(u domain.User) (*domain.User, error) {
	t := now()
	var id int64
	err := r.db.QueryRow(`INSERT INTO users(username, password, role, created_at, updated_at) VALUES($1,$2,$3,$4,$4) RETURNING id`,
		u.Username, u.Password, u.Role, t).Scan(&id)
	if isUnique(err) {
		return nil, fmt.Errorf("user %q: %w", u.Username, domain.ErrConflict)
	}
	if err != nil {
		return nil, fmt.Errorf("creating user: %w", err)
	}
	return r.GetByID(id)
}

// keepsASuper is true for the row unless it is the only super user. It only
// holds under lockedUserWrite: two writes checking it at once could each see
// the other super and remove both.
const keepsASuper = `(role <> 'super' OR (SELECT COUNT(*) FROM users WHERE role = 'super') > 1)`

func (r *Repository) UpdateUser(id int64, u domain.User) (*domain.User, error) {
	err := r.userWrite(id, r.lockedUserWrite(
		`UPDATE users SET username=$1, password=COALESCE(NULLIF($2::text, ''), password), role=$3, updated_at=$4
		 WHERE id=$5 AND ($3::text = 'super' OR `+keepsASuper+`)`,
		u.Username, u.Password, u.Role, now(), id))
	if isUnique(err) {
		return nil, fmt.Errorf("user %q: %w", u.Username, domain.ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	return r.GetByID(id)
}

func (r *Repository) DeleteUser(id int64) error {
	return r.userWrite(id, r.lockedUserWrite(`DELETE FROM users WHERE id=$1 AND `+keepsASuper, id))
}

// lockedUserWrite runs one write to users while holding a lock that only other
// user writes wait for (reads go on), so the last-super check cannot race.
// A write that matched no row is domain.ErrNotFound.
func (r *Repository) lockedUserWrite(query string, args ...any) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.Exec(`LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("locking users: %w", err)
	}
	if err := affectedOne(tx.Exec(query, args...)); err != nil {
		return err
	}
	return tx.Commit()
}

// userWrite tells a missing user from one the last-super rule protected.
func (r *Repository) userWrite(id int64, err error) error {
	if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if _, getErr := r.GetByID(id); getErr != nil {
		return getErr
	}
	return domain.ErrLastSuper
}

func (r *Repository) CountUsers() (int, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}
