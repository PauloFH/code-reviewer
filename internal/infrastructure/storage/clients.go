package storage

import (
	"fmt"

	"github.com/paulofh/code-reviewer/internal/domain"
)

const clientColumns = `id,name,platform,base_url,token,webhook_secret,username,created_at,updated_at`

func (r *Repository) CountClients() (int, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM clients`).Scan(&n)
	return n, err
}

func (r *Repository) ListClients() ([]domain.Client, error) {
	rows, err := r.db.Query(`SELECT ` + clientColumns + ` FROM clients ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Client
	for rows.Next() {
		c, err := r.scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *Repository) GetClient(name string) (*domain.Client, error) {
	c, err := r.scanClient(r.db.QueryRow(`SELECT `+clientColumns+` FROM clients WHERE name=$1`, name))
	if err != nil {
		return nil, notFound(err)
	}
	return &c, nil
}

const (
	insertClientSQL = `INSERT INTO clients(name,platform,base_url,token,webhook_secret,username,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$7)`
	seedClientSQL = insertClientSQL + ` ON CONFLICT (name) DO NOTHING`
)

func (r *Repository) CreateClient(c domain.Client) (*domain.Client, error) {
	if err := r.insertClient(insertClientSQL, c); err != nil {
		return nil, err
	}
	return r.GetClient(c.Name)
}

// SeedClients inserts the clients whose name is not stored yet.
func (r *Repository) SeedClients(clients []domain.Client) error {
	for _, c := range clients {
		if err := r.insertClient(seedClientSQL, c); err != nil {
			return fmt.Errorf("seeding client %q: %w", c.Name, err)
		}
	}
	return nil
}

func (r *Repository) insertClient(query string, c domain.Client) error {
	token, secret := c.Token, c.WebhookSecret
	if err := r.encryptEach(&token, &secret); err != nil {
		return fmt.Errorf("encrypting client secrets: %w", err)
	}
	t := now()
	_, err := r.db.Exec(query,
		c.Name, c.Platform, c.BaseURL, token, secret, c.Username, t)
	if isUnique(err) {
		return fmt.Errorf("client %q: %w", c.Name, domain.ErrConflict)
	}
	return err
}

func (r *Repository) UpdateClient(oldName string, c domain.Client) (*domain.Client, error) {
	token, secret := c.Token, c.WebhookSecret
	if err := r.encryptEach(&token, &secret); err != nil {
		return nil, fmt.Errorf("encrypting client secrets: %w", err)
	}
	err := affectedOne(r.db.Exec(`
		UPDATE clients SET name=$1,platform=$2,base_url=$3,token=$4,webhook_secret=$5,username=$6,updated_at=$7
		WHERE name=$8`,
		c.Name, c.Platform, c.BaseURL, token, secret, c.Username, now(), oldName))
	if isUnique(err) {
		return nil, fmt.Errorf("client %q: %w", c.Name, domain.ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	return r.GetClient(c.Name)
}

func (r *Repository) DeleteClient(name string) error {
	return affectedOne(r.db.Exec(`DELETE FROM clients WHERE name=$1`, name))
}

func (r *Repository) scanClient(s scanner) (domain.Client, error) {
	var c domain.Client
	err := s.Scan(&c.ID, &c.Name, &c.Platform, &c.BaseURL, &c.Token, &c.WebhookSecret, &c.Username, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return c, err
	}
	if err := r.decryptEach(&c.Token, &c.WebhookSecret); err != nil {
		return c, fmt.Errorf("decrypting secrets of client %q: %w", c.Name, err)
	}
	return c, nil
}
