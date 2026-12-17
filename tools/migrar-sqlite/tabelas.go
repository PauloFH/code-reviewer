package main

// tipo diz como uma coluna sai do SQLite e entra no Postgres.
type tipo int

const (
	inteiro      tipo = iota // INTEGER NOT NULL
	inteiroNulo              // INTEGER que aceita NULL
	texto                    // TEXT NOT NULL
	textoNulo                // TEXT que aceita NULL
	fracionario              // REAL NOT NULL
	booleano                 // INTEGER 0/1 → BOOLEAN
	instante                 // DATETIME NOT NULL → TIMESTAMPTZ
	instanteNulo             // DATETIME que aceita NULL
)

type coluna struct {
	nome string
	tipo tipo
}

type tabela struct {
	nome    string
	colunas []coluna
	// ignoradas existem no SQLite e não no Postgres; conferidas antes da cópia.
	ignoradas []string
}

// tabelas é tudo o que o SQLite da versão 10 guarda, pais antes dos filhos
// (as chaves estrangeiras valem durante a cópia). schema_migrations fica de
// fora: o Postgres tem o próprio histórico.
var tabelas = []tabela{
	{nome: "clients", colunas: []coluna{
		{"id", inteiro}, {"name", texto}, {"platform", texto}, {"base_url", texto},
		{"token", texto}, {"webhook_secret", texto}, {"username", texto},
		{"created_at", instante}, {"updated_at", instante},
	}, ignoradas: []string{"secrets_encrypted"}},
	{nome: "users", colunas: []coluna{
		{"id", inteiro}, {"username", texto}, {"password", texto}, {"role", texto},
		{"created_at", instante}, {"updated_at", instante},
	}},
	{nome: "prompts", colunas: []coluna{
		{"id", inteiro}, {"name", texto}, {"system_prompt", texto}, {"output_template", texto},
		{"created_at", instante}, {"updated_at", instante},
	}},
	{nome: "prompt_assignments", colunas: []coluna{
		{"id", inteiro}, {"prompt_id", inteiro}, {"scope", texto}, {"client_name", texto}, {"project_ref", texto},
	}},
	{nome: "review_profiles", colunas: []coluna{
		{"id", inteiro}, {"name", texto}, {"include_related", booleano}, {"agentic", booleano},
		{"execution", booleano}, {"max_iterations", inteiro}, {"created_at", instante}, {"updated_at", instante},
	}},
	{nome: "review_profile_assignments", colunas: []coluna{
		{"id", inteiro}, {"profile_id", inteiro}, {"scope", texto}, {"client_name", texto}, {"project_ref", texto},
	}},
	{nome: "ai_configs", colunas: []coluna{
		{"id", inteiro}, {"name", texto}, {"provider", texto}, {"mode", texto}, {"base_url", texto}, {"model", texto},
		{"api_key_enc", texto}, {"oauth_access_enc", texto}, {"oauth_refresh_enc", texto},
		{"oauth_expires_at", instanteNulo}, {"price_in", fracionario}, {"price_out", fracionario},
		{"timeout_seconds", inteiro}, {"max_tokens", inteiro}, {"created_at", instante}, {"updated_at", instante},
	}},
	{nome: "ai_config_assignments", colunas: []coluna{
		{"id", inteiro}, {"config_id", inteiro}, {"scope", texto}, {"client_name", texto}, {"project_ref", texto},
	}},
	{nome: "reviewed_merge_requests", colunas: []coluna{
		{"id", inteiro}, {"client_name", texto}, {"project_ref", texto}, {"mr_iid", inteiro}, {"mr_id", inteiroNulo},
		{"reviewed_user", texto}, {"reviewed_at", instante}, {"review_head_sha", texto}, {"review_body", texto},
	}},
	{nome: "review_events", colunas: []coluna{
		{"id", inteiro}, {"client_name", texto}, {"project_ref", texto}, {"mr_iid", inteiro}, {"mr_id", inteiroNulo},
		{"mr_title", texto}, {"mr_url", texto}, {"author_username", texto},
		{"prompt_tokens", inteiro}, {"completion_tokens", inteiro}, {"total_tokens", inteiro},
		{"cost_usd", fracionario}, {"duration_ms", inteiro}, {"status", texto}, {"error_message", textoNulo},
		{"reviewed_at", instante},
	}},
}
