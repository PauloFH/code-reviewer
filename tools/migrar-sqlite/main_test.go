package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paulofh/code-reviewer/internal/domain"
	"github.com/paulofh/code-reviewer/internal/infrastructure/storage"
)

// chaveTeste é base64 de "0123456789abcdef0123456789abcdef".
const chaveTeste = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// cifrar grava um segredo como o serviço grava: base64(nonce || AES-256-GCM).
func cifrar(t *testing.T, texto string) string {
	t.Helper()
	k, _ := base64.StdEncoding.DecodeString(chaveTeste)
	b, _ := aes.NewCipher(k)
	g, _ := cipher.NewGCM(b)
	nonce := make([]byte, g.NonceSize())
	_, _ = rand.Read(nonce)
	return base64.StdEncoding.EncodeToString(g.Seal(nonce, nonce, []byte(texto), nil))
}

// sqliteDeProducao monta um SQLite com o esquema v10 e uma linha de cada tipo de dado, nos
// formatos que o go-sqlite3 gravava (time.Time com fuso) e que o datetime('now') grava.
func sqliteDeProducao(t *testing.T, extra ...string) string {
	t.Helper()
	caminho := filepath.Join(t.TempDir(), "reviewer.db")
	db, err := sql.Open("sqlite", caminho)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	esquema, err := os.ReadFile("testdata/esquema-sqlite-v10.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{string(esquema),
		`INSERT INTO clients(id,name,platform,base_url,token,webhook_secret,username,created_at,updated_at,secrets_encrypted)
		 VALUES(7,'acme','gitlab','https://gitlab.example','` + cifrar(t, "glpat-real") + `','` + cifrar(t, "whsec") + `','bot',
		        '2025-01-02 03:04:05.123456789+00:00','2025-06-01 10:00:00+00:00',1)`,
		`INSERT INTO users(id,username,password,role,created_at,updated_at) VALUES(3,'paulo','$2a$hash','super',datetime('now'),datetime('now'))`,
		`INSERT INTO prompts(id,name,system_prompt,output_template,created_at,updated_at) VALUES(9,'Meu prompt','sys','tpl',datetime('now'),datetime('now'))`,
		`INSERT INTO prompt_assignments(prompt_id,scope,client_name,project_ref) VALUES(9,'project','acme','grupo/app')`,
		`INSERT INTO review_profiles(id,name,include_related,agentic,execution,max_iterations,created_at,updated_at) VALUES(5,'Fundo',1,1,0,12,datetime('now'),datetime('now'))`,
		`INSERT INTO review_profile_assignments(profile_id,scope,client_name,project_ref) VALUES(5,'client','acme','')`,
		`INSERT INTO ai_configs(id,name,provider,mode,api_key_enc,oauth_access_enc,oauth_refresh_enc,oauth_expires_at,price_in,price_out,timeout_seconds,max_tokens,created_at,updated_at)
		 VALUES(4,'Claude','claude','account','','` + cifrar(t, "acesso") + `','` + cifrar(t, "refresh") + `','2026-12-31 23:59:59+00:00',3.5,15.25,90,8000,datetime('now'),datetime('now'))`,
		`INSERT INTO ai_config_assignments(config_id,scope,client_name,project_ref) VALUES(4,'global','','')`,
		`INSERT INTO reviewed_merge_requests(id,client_name,project_ref,mr_iid,mr_id,reviewed_user,reviewed_at,review_head_sha,review_body)
		 VALUES(40,'acme','grupo/app',12,NULL,'bot','2026-03-10 09:15:30.5+00:00','abc123','texto da revisão')`,
		`INSERT INTO review_events(id,client_name,project_ref,mr_iid,mr_id,mr_title,mr_url,author_username,prompt_tokens,completion_tokens,total_tokens,cost_usd,duration_ms,status,error_message,reviewed_at)
		 VALUES(100,'acme','grupo/app',12,3000000000,'Corrige login','https://x/mr/12','ana',10,20,30,0.125,4500,'success',NULL,'2026-03-10 09:15:30.5+00:00')`,
		`INSERT INTO review_events(id,client_name,project_ref,mr_iid,status,error_message,reviewed_at) VALUES(101,'acme','grupo/app',13,'error','falhou','2026-03-11 00:30:00+00:00')`,
	}
	for _, s := range append(stmts, extra...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("montando o SQLite: %v\n%s", err, s)
		}
	}
	return caminho
}

func urlDeTeste(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL is required in CI")
		}
		t.Skip("TEST_DATABASE_URL not set; see CLAUDE.md, Testes")
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "m_" + hex.EncodeToString(b)
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		admin.Close()
	})
	u, _ := url.Parse(base)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func TestMigrarCopiaTudoComIdsESegredos(t *testing.T) {
	destino := urlDeTeste(t)
	var saida strings.Builder
	if err := migrar(context.Background(), sqliteDeProducao(t), destino, chaveTeste, &saida); err != nil {
		t.Fatalf("migrar: %v", err)
	}
	if strings.Contains(saida.String(), "glpat") {
		t.Fatal("a saída mostrou um segredo")
	}

	repo, err := storage.Open(destino, chaveTeste)
	if err != nil {
		t.Fatalf("o serviço não abre o banco migrado: %v", err)
	}
	defer repo.Close()

	c, err := repo.GetClient("acme")
	if err != nil || c.ID != 7 || c.Token != "glpat-real" || c.WebhookSecret != "whsec" {
		t.Fatalf("client: %+v %v", c, err)
	}
	if want := time.Date(2025, 1, 2, 3, 4, 5, 123456000, time.UTC); !c.CreatedAt.Equal(want) {
		t.Fatalf("created_at = %v, want %v", c.CreatedAt, want)
	}
	if u, err := repo.GetByUsername("paulo"); err != nil || u.ID != 3 || u.Role != domain.RoleSuper || u.CreatedAt.IsZero() {
		t.Fatalf("user: %+v %v", u, err)
	}

	// Os padrões do esquema novo saem; valem os da origem, com os ids dela.
	if p, err := repo.Prompts().Resolve("acme", "grupo/app"); err != nil || p == nil || p.ID != 9 {
		t.Fatalf("prompt do projeto: %+v %v", p, err)
	}
	// A origem tem o prompt e o perfil padrão dela (migrations 003 e 007) e mais um de cada.
	if list, _ := repo.Prompts().List(); len(list) != 2 {
		t.Fatalf("%d prompts, want os 2 da origem", len(list))
	}
	if list, _ := repo.ReviewProfiles().List(); len(list) != 2 {
		t.Fatalf("%d perfis, want os 2 da origem", len(list))
	}
	if p, err := repo.ReviewProfiles().Resolve("acme", "x"); err != nil || p == nil || !p.IncludeRelated || !p.Agentic || p.Execution || p.MaxIterations != 12 {
		t.Fatalf("perfil: %+v %v", p, err)
	}
	ai, err := repo.AIConfigs().Resolve("qualquer", "x")
	if err != nil || ai == nil || ai.OAuthAccessToken != "acesso" || ai.OAuthRefreshToken != "refresh" || ai.PricePerMOutputTokens != 15.25 || ai.MaxTokens != 8000 {
		t.Fatalf("config de IA: %+v %v", ai, err)
	}
	if want := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC); !ai.OAuthExpiresAt.Equal(want) {
		t.Fatalf("oauth_expires_at = %v", ai.OAuthExpiresAt)
	}

	h, err := repo.GetReviewHistory("acme", "grupo/app", 12, "bot")
	if err != nil || h == nil || h.Body != "texto da revisão" || h.HeadSHA != "abc123" {
		t.Fatalf("histórico: %+v %v", h, err)
	}
	if claimed, _ := repo.ClaimReview("acme", "grupo/app", 12, 1, "bot"); claimed {
		t.Fatal("a claim migrada não impede a revisão repetida")
	}
	events, err := repo.ListEvents(domain.ReviewEventFilter{})
	if err != nil || len(events) != 2 {
		t.Fatalf("eventos: %+v %v", events, err)
	}
	if e := events[1]; e.ID != 100 || e.MRID != 3_000_000_000 || e.CostUSD != 0.125 || e.ErrorMessage != "" ||
		!e.ReviewedAt.Equal(time.Date(2026, 3, 10, 9, 15, 30, 500_000_000, time.UTC)) {
		t.Fatalf("evento 100: %+v", e)
	}
	if events[0].ErrorMessage != "falhou" {
		t.Fatalf("evento 101: %+v", events[0])
	}

	// Ids explícitos: o próximo insert do serviço não pode colidir com eles.
	novo, err := repo.CreateUser(domain.User{Username: "nova", Password: "h", Role: domain.RolePadrao})
	if err != nil || novo.ID != 4 {
		t.Fatalf("usuário novo depois da migração: %+v %v", novo, err)
	}
}

func TestMigrarRecusaDestinoComDados(t *testing.T) {
	destino := urlDeTeste(t)
	origem := sqliteDeProducao(t)
	if err := migrar(context.Background(), origem, destino, chaveTeste, io.Discard); err != nil {
		t.Fatalf("primeira cópia: %v", err)
	}
	err := migrar(context.Background(), origem, destino, chaveTeste, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "já tem dados") {
		t.Fatalf("segunda cópia = %v, want recusa", err)
	}
}

func TestMigrarRecusaOrigemQueNaoConhece(t *testing.T) {
	for nome, extra := range map[string]string{
		"texto puro":        `INSERT INTO clients(name,platform,base_url,token,webhook_secret,username,created_at,updated_at) VALUES('velho','github','u','ghp-puro','s','bot',datetime('now'),datetime('now'))`,
		"coluna nova":       `ALTER TABLE users ADD COLUMN email TEXT`,
		"tabela nova":       `CREATE TABLE notas (id INTEGER PRIMARY KEY)`,
		"versão nova":       `INSERT INTO schema_migrations(version, applied_at) VALUES (11, datetime('now'))`,
		"booleano torto":    `UPDATE review_profiles SET agentic = 2 WHERE id = 5`,
		"fração em inteiro": `UPDATE review_events SET duration_ms = 1.5 WHERE id = 100`,
		"data numérica":     `UPDATE users SET created_at = 1700000000 WHERE id = 3`,
	} {
		t.Run(nome, func(t *testing.T) {
			destino := urlDeTeste(t)
			if err := migrar(context.Background(), sqliteDeProducao(t, extra), destino, chaveTeste, io.Discard); err == nil {
				t.Fatal("migrar aceitou uma origem fora do esquema conhecido")
			}
		})
	}
}

func TestMigrarRecusaChaveErrada(t *testing.T) {
	outra := "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="
	destino := urlDeTeste(t)
	origem := sqliteDeProducao(t)
	if err := migrar(context.Background(), origem, destino, outra, io.Discard); err == nil {
		t.Fatal("migrar aceitou uma chave que não decifra os segredos")
	}
	// Nada foi copiado: a cópia com a chave certa ainda encontra o destino vazio.
	if err := migrar(context.Background(), origem, destino, chaveTeste, io.Discard); err != nil {
		t.Fatalf("depois da chave errada: %v", err)
	}
}

// Um destino só com contagens "de banco novo" ainda pode ter dado de alguém: um prompt padrão
// editado, ou uma tabela que o TRUNCATE ... CASCADE levaria junto.
func TestMigrarRecusaDestinoComPadraoEditadoOuTabelaEstranha(t *testing.T) {
	for nome, mexer := range map[string]func(*storage.Repository, string) error{
		"prompt editado": func(repo *storage.Repository, _ string) error {
			_, err := repo.Prompts().Update(1, domain.Prompt{Name: "Prompt Padrão", SystemPrompt: "meu"})
			return err
		},
		"tabela estranha": func(_ *storage.Repository, destino string) error {
			db, err := sql.Open("pgx", destino)
			if err != nil {
				return err
			}
			defer db.Close()
			_, err = db.Exec(`CREATE TABLE notas (prompt_id BIGINT REFERENCES prompts(id))`)
			return err
		},
	} {
		t.Run(nome, func(t *testing.T) {
			destino := urlDeTeste(t)
			repo, err := storage.Open(destino, chaveTeste)
			if err != nil {
				t.Fatal(err)
			}
			if err := mexer(repo, destino); err != nil {
				t.Fatal(err)
			}
			_ = repo.Close()
			if err := migrar(context.Background(), sqliteDeProducao(t), destino, chaveTeste, io.Discard); err == nil {
				t.Fatal("migrar apagou dados que já estavam no destino")
			}
		})
	}
}
