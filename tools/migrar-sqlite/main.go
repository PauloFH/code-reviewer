// Comando migrar-sqlite copia o banco SQLite do code-reviewer (esquema na versão 10, o último
// antes do Postgres) para o Postgres de DATABASE_URL, com os mesmos ids e os segredos ainda
// cifrados com a mesma chave:
//
//	DATABASE_URL=postgres://... AI_CONFIG_ENC_KEY=... migrar-sqlite /caminho/reviewer.db
//
// O destino precisa estar vazio, só com os padrões intactos que o esquema cria. A origem é lida
// num retrato único; no destino, travado, a cópia e a comparação linha a linha rodam numa
// transação só, então uma falha não deixa nada para trás e o comando pode rodar de novo. Por fim
// ele abre o repositório com a chave, decifrando cada segredo. Nunca imprime valores das linhas.
//
// Fica num módulo à parte para o serviço não depender do SQLite.
package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // driver "pgx"
	_ "modernc.org/sqlite"             // driver "sqlite", sem CGo

	"github.com/paulofh/code-reviewer/internal/infrastructure/storage"
)

// versaoSQLite é a última versão do esquema do SQLite; o mapeamento em tabelas.go é dela.
const versaoSQLite = 10

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "uso: DATABASE_URL=... AI_CONFIG_ENC_KEY=... migrar-sqlite /caminho/reviewer.db")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := migrar(ctx, os.Args[1], os.Getenv("DATABASE_URL"), os.Getenv("AI_CONFIG_ENC_KEY"), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
}

func migrar(ctx context.Context, caminho, databaseURL, chave string, saida io.Writer) error {
	if databaseURL == "" || chave == "" {
		return errors.New("DATABASE_URL e AI_CONFIG_ENC_KEY são obrigatórias")
	}
	if _, err := os.Stat(caminho); err != nil {
		return err
	}
	origem, err := sql.Open("sqlite", "file:"+caminho+"?mode=ro")
	if err != nil {
		return err
	}
	defer origem.Close()
	// Tudo da origem é lido numa transação só: um retrato único, mesmo que algo ainda grave nela.
	fonte, err := origem.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = fonte.Rollback() }()
	if err := conferirOrigem(ctx, fonte); err != nil {
		return fmt.Errorf("origem: %w", err)
	}
	if err := conferirChave(ctx, fonte, chave); err != nil {
		return fmt.Errorf("origem: %w", err)
	}

	// Cria o esquema no destino com o código do serviço (e confere a chave, se já houver segredos).
	repo, err := storage.Open(databaseURL, chave)
	if err != nil {
		return fmt.Errorf("abrindo o destino: %w", err)
	}
	_ = repo.Close()

	destino, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return err
	}
	defer destino.Close()
	// Copia e confere na mesma transação: se a conferência falhar, nada fica no destino.
	copiadas, err := copiar(ctx, fonte, destino)
	if err != nil {
		return err
	}
	// Os segredos já decifraram na origem e chegaram iguais; aqui é o código do serviço que lê.
	if err := decifrarTudo(databaseURL, chave); err != nil {
		return fmt.Errorf("conferindo os segredos: %w", err)
	}
	for _, t := range tabelas {
		fmt.Fprintf(saida, "%-28s %d linhas\n", t.nome, copiadas[t.nome])
	}
	fmt.Fprintln(saida, "cópia conferida: mesmas linhas nas duas pontas e todos os segredos decifram com a chave")
	return nil
}

// consulta é o que se lê de um banco: *sql.DB ou *sql.Tx.
type consulta interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tiposAceitos são os typeof() do SQLite que cada tipo aceita sem perder nada: um 1.5 numa coluna
// inteira, por exemplo, viraria 1 no CAST e passaria despercebido.
var tiposAceitos = map[tipo]string{
	inteiro: "'integer'", inteiroNulo: "'integer','null'", booleano: "'integer'",
	fracionario: "'real','integer'", texto: "'text'", textoNulo: "'text','null'",
	instante: "'text'", instanteNulo: "'text','null'",
}

// conferirOrigem recusa um SQLite que não seja exatamente o esquema que tabelas.go conhece,
// para nenhuma tabela ou coluna ficar para trás em silêncio, nem valor de tipo inesperado.
func conferirOrigem(ctx context.Context, db consulta) error {
	var versao int
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&versao); err != nil {
		return fmt.Errorf("lendo a versão do esquema: %w", err)
	}
	if versao != versaoSQLite {
		return fmt.Errorf("esquema na versão %d; este comando copia a versão %d", versao, versaoSQLite)
	}

	nomes, err := lerNomes(ctx, db, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return err
	}
	esperadas := []string{"schema_migrations"}
	for _, t := range tabelas {
		esperadas = append(esperadas, t.nome)
	}
	if err := mesmoConjunto("tabelas", nomes, esperadas); err != nil {
		return err
	}
	for _, t := range tabelas {
		cols, err := lerNomes(ctx, db, `SELECT name FROM pragma_table_info(?)`, t.nome)
		if err != nil {
			return err
		}
		esperadas := slices.Clone(t.ignoradas)
		for _, c := range t.colunas {
			esperadas = append(esperadas, c.nome)
		}
		if err := mesmoConjunto("colunas de "+t.nome, cols, esperadas); err != nil {
			return err
		}
		for _, c := range t.colunas {
			var ruins int
			q := `SELECT COUNT(*) FROM ` + t.nome + ` WHERE typeof(` + c.nome + `) NOT IN (` + tiposAceitos[c.tipo] + `)` //nolint:gosec // G202: só nomes fixos de tabelas.go
			if err := db.QueryRowContext(ctx, q).Scan(&ruins); err != nil {
				return err
			}
			if ruins > 0 {
				return fmt.Errorf("%s.%s: %d valores de tipo inesperado", t.nome, c.nome, ruins)
			}
		}
	}

	// Texto puro iria para o WAL e para os backups do Postgres: a versão antiga do serviço já
	// cifra essas linhas ao subir, então abra o SQLite com ela antes de migrar.
	var puros int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE secrets_encrypted = 0 AND (token <> '' OR webhook_secret <> '')`).Scan(&puros); err != nil {
		return err
	}
	if puros > 0 {
		return fmt.Errorf("%d clients com token em texto puro; suba a versão SQLite do serviço uma vez para cifrá-los", puros)
	}
	return nil
}

func lerNomes(ctx context.Context, db consulta, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func mesmoConjunto(o string, tem, quer []string) error {
	slices.Sort(tem)
	slices.Sort(quer)
	if !slices.Equal(tem, quer) {
		return fmt.Errorf("%s inesperadas: %v (este comando conhece %v)", o, tem, quer)
	}
	return nil
}

// padroes descreve o que um Postgres recém-criado pelo serviço já tem: o prompt e o perfil padrão,
// nunca editados, cada um com a atribuição global. Qualquer outra linha é dado de alguém.
var padroes = map[string]string{
	"prompts":                    `name = 'Prompt Padrão' AND created_at = updated_at`,
	"prompt_assignments":         `scope = 'global' AND prompt_id = (SELECT id FROM prompts WHERE name = 'Prompt Padrão')`,
	"review_profiles":            `name = 'Diff' AND created_at = updated_at AND NOT include_related AND NOT agentic AND NOT execution AND max_iterations = 0`,
	"review_profile_assignments": `scope = 'global' AND profile_id = (SELECT id FROM review_profiles WHERE name = 'Diff')`,
}

// conferirDestinoVazio recusa um destino com qualquer dado além dos padrões do esquema, ou com
// tabelas que o comando não conhece (o TRUNCATE ... CASCADE poderia apagá-las).
func conferirDestinoVazio(ctx context.Context, tx *sql.Tx) error {
	existentes, err := lerNomes(ctx, tx, `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		return err
	}
	conhecidas := map[string]bool{"schema_migrations": true}
	for _, t := range tabelas {
		conhecidas[t.nome] = true
	}
	for _, n := range existentes {
		if !conhecidas[n] {
			return fmt.Errorf("o destino tem a tabela %s, que este comando não conhece: use um banco vazio", n)
		}
	}
	for _, t := range tabelas {
		filtro := "TRUE"
		if p, ok := padroes[t.nome]; ok {
			filtro = "NOT (" + p + ")"
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t.nome+` WHERE `+filtro).Scan(&n); err != nil { //nolint:gosec // G202: só nomes e filtros fixos
			return err
		}
		if n > 0 {
			return fmt.Errorf("o destino já tem dados em %s (%d linhas além dos padrões): use um banco vazio", t.nome, n)
		}
	}
	return nil
}

func copiar(ctx context.Context, origem consulta, destino *sql.DB) (map[string]int, error) {
	tx, err := destino.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op depois do Commit

	nomes := make([]string, len(tabelas))
	for i, t := range tabelas {
		nomes[i] = t.nome
	}
	// Ninguém grava no destino entre a conferência e o fim da cópia (nem um pod que subiu antes da hora).
	if _, err := tx.ExecContext(ctx, `LOCK TABLE `+strings.Join(nomes, ", ")+` IN ACCESS EXCLUSIVE MODE`); err != nil {
		return nil, fmt.Errorf("travando o destino: %w", err)
	}
	if err := conferirDestinoVazio(ctx, tx); err != nil {
		return nil, err
	}
	// Tira os padrões do esquema: a origem traz os dela, com os ids que as atribuições usam.
	if _, err := tx.ExecContext(ctx, `TRUNCATE `+strings.Join(nomes, ", ")+` RESTART IDENTITY CASCADE`); err != nil {
		return nil, err
	}

	copiadas := map[string]int{}
	for _, t := range tabelas {
		linhas, err := lerOrigem(ctx, origem, t)
		if err != nil {
			return nil, fmt.Errorf("copiando %s: %w", t.nome, err)
		}
		marcas := make([]string, len(t.colunas))
		for i := range t.colunas {
			marcas[i] = fmt.Sprintf("$%d", i+1)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+t.nome+` (`+t.lista()+`) VALUES (`+strings.Join(marcas, ", ")+`)`) //nolint:gosec // G202: só nomes fixos de tabelas.go, nunca entrada externa
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.nome, err)
		}
		for _, l := range linhas {
			if _, err := stmt.ExecContext(ctx, l...); err != nil {
				stmt.Close()
				return nil, fmt.Errorf("%s, id %v: %w", t.nome, l[0], err)
			}
		}
		stmt.Close()
		// Ids explícitos não avançam a identidade: o próximo insert do serviço colidiria.
		if _, err := tx.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence('`+t.nome+`', 'id'), COALESCE(MAX(id), 0) + 1, false) FROM `+t.nome); err != nil { //nolint:gosec // G202: só nomes fixos de tabelas.go, nunca entrada externa
			return nil, fmt.Errorf("%s: acertando a sequência: %w", t.nome, err)
		}
		copiadas[t.nome] = len(linhas)
	}
	if err := conferirCopia(ctx, origem, tx); err != nil {
		return nil, fmt.Errorf("conferindo a cópia: %w", err)
	}
	return copiadas, tx.Commit()
}

func (t tabela) lista() string {
	nomes := make([]string, len(t.colunas))
	for i, c := range t.colunas {
		nomes[i] = c.nome
	}
	return strings.Join(nomes, ", ")
}

// lerOrigem lê a tabela do SQLite já nos tipos que o Postgres recebe. O SQLite aceita qualquer
// valor em qualquer coluna, então cada um passa por CAST e por uma conversão que recusa o inesperado.
func lerOrigem(ctx context.Context, db consulta, t tabela) ([][]any, error) {
	exprs := make([]string, len(t.colunas))
	for i, c := range t.colunas {
		switch c.tipo {
		case inteiro, inteiroNulo, booleano:
			exprs[i] = "CAST(" + c.nome + " AS INTEGER)"
		case fracionario:
			exprs[i] = "CAST(" + c.nome + " AS REAL)"
		default:
			exprs[i] = "CAST(" + c.nome + " AS TEXT)"
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT `+strings.Join(exprs, ", ")+` FROM `+t.nome+` ORDER BY id`) //nolint:gosec // G202: só nomes fixos de tabelas.go, nunca entrada externa
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]any
	for rows.Next() {
		crus := make([]any, len(t.colunas))
		for i, c := range t.colunas {
			switch c.tipo {
			case inteiro, inteiroNulo, booleano:
				crus[i] = new(sql.NullInt64)
			case fracionario:
				crus[i] = new(sql.NullFloat64)
			default:
				crus[i] = new(sql.NullString)
			}
		}
		if err := rows.Scan(crus...); err != nil {
			return nil, err
		}
		linha := make([]any, len(t.colunas))
		for i, c := range t.colunas {
			v, err := daOrigem(c.tipo, crus[i])
			if err != nil {
				return nil, fmt.Errorf("id %v, coluna %s: %w", crus[0].(*sql.NullInt64).Int64, c.nome, err)
			}
			linha[i] = v
		}
		out = append(out, linha)
	}
	return out, rows.Err()
}

var errNulo = errors.New("NULL numa coluna NOT NULL")

func daOrigem(tp tipo, cru any) (any, error) {
	switch v := cru.(type) {
	case *sql.NullInt64:
		switch {
		case !v.Valid && tp == inteiroNulo:
			return nil, nil
		case !v.Valid:
			return nil, errNulo
		case tp == booleano && v.Int64 != 0 && v.Int64 != 1:
			return nil, fmt.Errorf("booleano com valor %d", v.Int64)
		case tp == booleano:
			return v.Int64 == 1, nil
		}
		return v.Int64, nil
	case *sql.NullFloat64:
		if !v.Valid {
			return nil, errNulo
		}
		return v.Float64, nil
	case *sql.NullString:
		if !v.Valid {
			if tp == textoNulo || tp == instanteNulo {
				return nil, nil
			}
			return nil, errNulo
		}
		if tp == instante || tp == instanteNulo {
			return lerInstante(v.String)
		}
		return v.String, nil
	}
	return nil, fmt.Errorf("tipo inesperado %T", cru)
}

// formatos são os jeitos como o SQLite do serviço guardou datas: o go-sqlite3 grava
// time.Time no primeiro, e o datetime('now') das migrations, sem fuso, em UTC.
var formatos = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04",
	"2006-01-02",
}

func lerInstante(s string) (time.Time, error) {
	for _, f := range formatos {
		if t, err := time.ParseInLocation(f, s, time.UTC); err == nil {
			// O Postgres guarda microssegundos: cortar aqui deixa as duas pontas comparáveis.
			return t.UTC().Truncate(time.Microsecond), nil
		}
	}
	return time.Time{}, fmt.Errorf("data em formato desconhecido: %q", s)
}

// conferirCopia relê o destino e compara cada linha com a origem convertida.
func conferirCopia(ctx context.Context, origem, destino consulta) error {
	for _, t := range tabelas {
		quer, err := lerOrigem(ctx, origem, t)
		if err != nil {
			return fmt.Errorf("%s: %w", t.nome, err)
		}
		tem, err := lerDestino(ctx, destino, t)
		if err != nil {
			return fmt.Errorf("%s: %w", t.nome, err)
		}
		if len(tem) != len(quer) {
			return fmt.Errorf("%s: %d linhas no destino, %d na origem", t.nome, len(tem), len(quer))
		}
		for i := range quer {
			for j, c := range t.colunas {
				if !igual(quer[i][j], tem[i][j]) {
					// Sem os valores: podem ser segredos ou dados de usuários.
					return fmt.Errorf("%s, id %v: a coluna %s difere", t.nome, quer[i][0], c.nome)
				}
			}
		}
	}
	return nil
}

func lerDestino(ctx context.Context, db consulta, t tabela) ([][]any, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+t.lista()+` FROM `+t.nome+` ORDER BY id`) //nolint:gosec // G202: só nomes fixos de tabelas.go, nunca entrada externa
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]any
	for rows.Next() {
		crus := make([]any, len(t.colunas))
		for i, c := range t.colunas {
			switch c.tipo {
			case inteiro, inteiroNulo:
				crus[i] = new(sql.NullInt64)
			case booleano:
				crus[i] = new(sql.NullBool)
			case fracionario:
				crus[i] = new(sql.NullFloat64)
			case instante, instanteNulo:
				crus[i] = new(sql.NullTime)
			default:
				crus[i] = new(sql.NullString)
			}
		}
		if err := rows.Scan(crus...); err != nil {
			return nil, err
		}
		linha := make([]any, len(t.colunas))
		for i, cru := range crus {
			switch v := cru.(type) {
			case *sql.NullInt64:
				linha[i] = valido(v.Valid, v.Int64)
			case *sql.NullBool:
				linha[i] = valido(v.Valid, v.Bool)
			case *sql.NullFloat64:
				linha[i] = valido(v.Valid, v.Float64)
			case *sql.NullTime:
				linha[i] = valido(v.Valid, v.Time.UTC())
			case *sql.NullString:
				linha[i] = valido(v.Valid, v.String)
			}
		}
		out = append(out, linha)
	}
	return out, rows.Err()
}

func valido[T any](ok bool, v T) any {
	if !ok {
		return nil
	}
	return v
}

func igual(a, b any) bool {
	if ta, ok := a.(time.Time); ok {
		tb, ok := b.(time.Time)
		return ok && ta.Equal(tb)
	}
	return a == b
}

// conferirChave decifra cada segredo da origem antes de escrever no destino: com a chave errada,
// nada é copiado. O formato é o do storage, base64(nonce || AES-256-GCM).
func conferirChave(ctx context.Context, db consulta, chave string) error {
	k, err := base64.StdEncoding.DecodeString(chave)
	if err != nil || len(k) != 32 {
		return errors.New("AI_CONFIG_ENC_KEY precisa ser base64 de 32 bytes")
	}
	bloco, err := aes.NewCipher(k)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(bloco)
	if err != nil {
		return err
	}
	segredos, err := lerNomes(ctx, db, `
		SELECT token FROM clients WHERE token <> ''
		UNION ALL SELECT webhook_secret FROM clients WHERE webhook_secret <> ''
		UNION ALL SELECT api_key_enc FROM ai_configs WHERE api_key_enc <> ''
		UNION ALL SELECT oauth_access_enc FROM ai_configs WHERE oauth_access_enc <> ''
		UNION ALL SELECT oauth_refresh_enc FROM ai_configs WHERE oauth_refresh_enc <> ''`)
	if err != nil {
		return err
	}
	for i, s := range segredos {
		dado, err := base64.StdEncoding.DecodeString(s)
		if err == nil && len(dado) >= gcm.NonceSize() {
			_, err = gcm.Open(nil, dado[:gcm.NonceSize()], dado[gcm.NonceSize():], nil)
		}
		if err != nil || len(dado) < gcm.NonceSize() {
			return fmt.Errorf("o segredo %d de %d não decifra com AI_CONFIG_ENC_KEY", i+1, len(segredos))
		}
	}
	return nil
}

// decifrarTudo abre o destino como o serviço abre e lê cada segredo: um que não decifre falha aqui,
// não na primeira revisão.
func decifrarTudo(databaseURL, chave string) error {
	repo, err := storage.Open(databaseURL, chave)
	if err != nil {
		return err
	}
	defer repo.Close()
	if _, err := repo.ListClients(); err != nil {
		return err
	}
	_, err = repo.AIConfigs().List()
	return err
}
