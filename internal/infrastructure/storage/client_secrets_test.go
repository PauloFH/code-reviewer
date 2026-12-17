package storage

import (
	"errors"
	"strings"
	"testing"

	"github.com/paulofh/code-reviewer/internal/domain"
)

func rawClientSecrets(t *testing.T, repo *Repository, name string) (token, secret string) {
	t.Helper()
	err := repo.db.QueryRow(`SELECT token,webhook_secret FROM clients WHERE name=$1`, name).Scan(&token, &secret)
	if err != nil {
		t.Fatalf("raw select: %v", err)
	}
	return token, secret
}

func TestClientSecretsAreEncryptedAtRest(t *testing.T) {
	repo := newTestRepo(t)
	c := domain.Client{Name: "acme", Platform: "gitlab", BaseURL: "https://gitlab.com", Token: "glpat-segredo", WebhookSecret: "whsec", Username: "bot"}
	if _, err := repo.CreateClient(c); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}

	token, secret := rawClientSecrets(t, repo, "acme")
	if strings.Contains(token, "glpat") || secret == "whsec" {
		t.Fatalf("secrets stored in plaintext: token=%q secret=%q", token, secret)
	}

	got, err := repo.GetClient("acme")
	if err != nil || got == nil {
		t.Fatalf("GetClient: %v %v", got, err)
	}
	if got.Token != "glpat-segredo" || got.WebhookSecret != "whsec" {
		t.Fatalf("round trip lost secrets: %+v", got)
	}

	c.Token = "glpat-novo"
	if _, err := repo.UpdateClient("acme", c); err != nil {
		t.Fatalf("UpdateClient: %v", err)
	}
	if token, _ := rawClientSecrets(t, repo, "acme"); strings.Contains(token, "glpat") {
		t.Fatalf("updated token stored in plaintext: %q", token)
	}
	list, err := repo.ListClients()
	if err != nil || len(list) != 1 || list[0].Token != "glpat-novo" {
		t.Fatalf("ListClients after update: %+v %v", list, err)
	}
}

func TestSeedClientsKeepsStoredClients(t *testing.T) {
	repo := newTestRepo(t)
	if _, err := repo.CreateClient(domain.Client{Name: "acme", Platform: "gitlab", BaseURL: "u", Token: "atual", WebhookSecret: "s", Username: "bot"}); err != nil {
		t.Fatal(err)
	}
	seed := []domain.Client{
		{Name: "acme", Platform: "gitlab", BaseURL: "u", Token: "do-seed", WebhookSecret: "s", Username: "bot"},
		{Name: "globex", Platform: "github", BaseURL: "u", Token: "t", WebhookSecret: "s", Username: "bot"},
	}
	if err := repo.SeedClients(seed); err != nil {
		t.Fatalf("SeedClients: %v", err)
	}
	if got, _ := repo.GetClient("acme"); got.Token != "atual" {
		t.Fatalf("seed overwrote a stored client: token=%q", got.Token)
	}
	if n, _ := repo.CountClients(); n != 2 {
		t.Fatalf("clients = %d, want 2", n)
	}
	if _, err := repo.CreateClient(seed[1]); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate client: %v, want ErrConflict", err)
	}
}

func TestClientSecretsRequireEncryptionKey(t *testing.T) {
	repo, err := openAt(t, newTestSchemaURL(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, err = repo.CreateClient(domain.Client{Name: "x", Platform: "gitlab", BaseURL: "u", Token: "t", WebhookSecret: "s", Username: "bot"})
	if !errors.Is(err, ErrNoEncryptionKey) {
		t.Fatalf("CreateClient without key = %v; want ErrNoEncryptionKey", err)
	}
}

func TestOpenRefusesKeyThatCannotReadStoredSecrets(t *testing.T) {
	db := newTestSchemaURL(t)
	repo := newTestRepoAt(t, db)
	if _, err := repo.CreateClient(domain.Client{Name: "x", Platform: "gitlab", BaseURL: "u", Token: "t", WebhookSecret: "s", Username: "bot"}); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}
	_ = repo.Close()

	if _, err := openAt(t, db, "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="); err == nil {
		t.Fatal("Open with the wrong key must fail")
	}
	if _, err := openAt(t, db, ""); err == nil {
		t.Fatal("Open without a key must fail when secrets are stored")
	}
	if _, err := openAt(t, db, testEncKey); err != nil {
		t.Fatalf("reopening with the right key: %v", err)
	}
}
