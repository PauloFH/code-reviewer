# Guia de Implantação

Em produção, o Code Reviewer roda no cluster k3s, com imagem própria e dados no PostgreSQL do cluster. A seção seguinte descreve essa instalação.

As seções numeradas, de 1 a 17, descrevem a instalação antiga numa VM com Nginx, systemd e SQLite. Valem só como referência de Nginx, Cloudflare e webhooks: o serviço agora exige PostgreSQL (`DATABASE_URL`) e não guarda nada em disco.

---

## Arquitetura

```
Usuário / Plataforma Git
        │ HTTPS
        ▼
  Cloudflare (proxy + TLS)
        │ HTTPS (certificado de origem do Cloudflare)
        ▼
  Entrada única do cluster — Traefik na conta2-arm (só aceita IPs do Cloudflare)
        │ HTTP pela rede do cluster
        ▼
  Service 10.43.100.60:8080 — pod do code-reviewer, em qualquer nó amd64
        │
        ▼
  PostgreSQL banco/pg (10.43.100.30:5432), banco e usuário code_reviewer
```

A porta 8080 **não é exposta** para a internet: a NetworkPolicy só deixa a entrada e as sondas do kubelet chegarem ao pod.

---

## Produção atual: cluster k3s

O cluster segue o GitOps do Flux, em duas partes:

- **A carga** (Deployment e Service) está em [`k8s/`](../k8s/) deste repositório. O `k8s/kustomization.yaml` fixa o digest da imagem no ar. O Flux aplica a pasta a partir do branch `producao`, com a conta `code-reviewer/flux`, que só mexe em Deployments, Services, ConfigMaps, PVCs e Jobs deste namespace.
- **O resto** fica no repositório `infra-k3s`, em `apps/code-reviewer/`, aplicado como cluster-admin: o Namespace, as políticas `code-reviewer-imagem-propria` e `code-reviewer-deploy-so-imagem`, a NetworkPolicy, a conta do deploy e o próprio tenant do Flux (GitRepository e Kustomization).

Não aplique `k8s/` à mão: o Flux desfaz na reconciliação seguinte, e o caminho é o git. Para conferir uma mudança antes do merge, rode na `vpsarm` `kubectl diff --server-side --field-manager=kustomize-controller` com o resultado de `kubectl kustomize k8s`.

- **Imagem:** `ghcr.io/paulofh/code-reviewer`, privada, porque o binário leva o SDK privado. É só amd64.
  - O CI publica com o segredo `GHCR_TOKEN`, um token clássico do dono só com `write:packages`. Nunca use o `GITHUB_TOKEN`: o pacote que ele cria fica ligado a este repositório público e herda a visibilidade dele, ou seja, nasce público, e o GitHub não deixa um pacote público voltar a privado. Foi o que aconteceu na primeira publicação, apagada em seguida.
  - Uma tag por commit, sem `:main`. O Deployment só aceita imagem por digest (`@sha256:`), que não muda depois de aprovada.
  - Em PR, a imagem só é publicada com o rótulo `publicar-imagem`, para validar uma virada antes do merge.
  - Ela traz `git` e `ca-certificates` (a revisão agêntica clona repositórios) e roda como o usuário 10001, com a raiz só leitura.
- **Sem disco do nó:** os checkouts da revisão agêntica (`WORKSPACE_DIR=/workspaces`) e o `/tmp` são `emptyDir` e somem com o pod.
  - O pod roda em qualquer nó amd64 (as Micro, com a toleration de `tamanho=micro`), e o Pod Security do namespace é `restricted`.
- **Banco:** o PostgreSQL compartilhado `banco/pg`, com banco e usuário `code_reviewer` (sublinhado: o hífen exigiria aspas no SQL). Como criar está na seção "Dar um banco a um app" do repositório `infra-k3s`.
  - A senha (hex, que dispensa codificar na URL) é gerada na VPS e fica no Secret `banco/pg-code-reviewer`.
  - O `DATABASE_URL` é `postgres://code_reviewer:<senha>@10.43.100.30:5432/code_reviewer?sslmode=require`. O TLS não confere o certificado; entre os nós o tráfego já vai pelo Tailscale.
- **Variáveis:** ficam no Secret `code-reviewer-env`. `DATABASE_URL` e `AI_CONFIG_ENC_KEY` são obrigatórias.
  - Para trocar uma variável sem imprimir as outras:
    ```bash
    K="sudo k3s kubectl -n code-reviewer"
    $K patch secret code-reviewer-env --type=merge -p '{"stringData":{"LOG_LEVEL":"debug"}}'
    $K rollout restart deploy/code-reviewer
    ```
- **Credencial da imagem:** Secret `ghcr-code-reviewer` (`kubernetes.io/dockerconfigjson`), de um token clássico do GitHub só com `read:packages`.
  - Para criá-lo ou trocá-lo, rode na `vpsarm` o comando abaixo e digite o usuário e o token quando ele pedir. O token não passa pela linha de comando nem fica em arquivo:
    ```bash
    read -r -p 'usuário GitHub: ' u; read -r -s -p 'token read:packages: ' t; echo
    printf '{"auths":{"ghcr.io":{"auth":"%s"}}}' "$(printf '%s:%s' "$u" "$t" | base64 -w0)" \
      | sudo k3s kubectl -n code-reviewer create secret generic ghcr-code-reviewer \
          --type=kubernetes.io/dockerconfigjson --from-file=.dockerconfigjson=/dev/stdin \
          --dry-run=client -o yaml | sudo k3s kubectl apply -f -
    unset u t
    ```
- **Deploy:** depois da sua aprovação no ambiente `production`, o job `deploy` do CI:
  1. confere que o `main` ainda é o commit aprovado. Se andou, falha com "o main andou: aprove o deploy mais novo".
  2. grava o digest que o job `image` publicou em `k8s/kustomization.yaml`, num commit `deploy: code-reviewer <commit>` do `github-actions[bot]` no `main`. O push é sem `--force`: se o `main` andou, ele é recusado e nada vai ao ar.
  3. avança o branch `producao` com um commit que só tem a pasta `k8s/` desse commit. O Flux aplica em até 1 min.
  4. manda por SSH só `esperar sha256:<digest>` para `cr-deploy@147.15.56.190`, cuja chave só executa `/usr/local/bin/code-reviewer-deploy` ([`deploy/code-reviewer-deploy.sh`](../deploy/code-reviewer-deploy.sh)). O script espera até 8 min o Deployment fixar o digest, o rollout terminar, o pod rodar essa imagem e `https://reviewer.pauloholanda.com.br/healthz` responder.
  - A conta `code-reviewer-deploy` só lê o Deployment e os pods. A política `code-reviewer-imagem-propria` só aceita imagens `ghcr.io/paulofh/code-reviewer@sha256:`, inclusive vindas do Flux.
  - Não há rollback automático: se a versão nova não sobe, o `Recreate` já tirou o pod antigo e o serviço fica fora do ar até o rollback abaixo.
  - **Rollback:** faça `git revert` do commit `deploy: code-reviewer …` no `main`, dê push e aprove o deploy. O job vê que o commit só muda o `k8s/kustomization.yaml` e põe no ar o digest que o arquivo volta a fixar, sem regravar. Para tirar uma mudança de código de vez, reverta também o commit do código.
  - **Re-run:** se o job falhar depois de gravar no `main` (no `producao` ou no `esperar`), re-execute-o. Ele segue do commit do bot já gravado.
  - Depois de cada deploy, o `main` ganha o commit do bot: dê `git pull` antes do próximo push.
- **Um pod por vez (`Recreate`):** a renovação do OAuth da conta Claude troca o refresh token, e dois pods renovando juntos invalidariam o do outro. O pod antigo tem 90 s para drenar as revisões em andamento.
- **Logs:** `kubectl -n code-reviewer logs deploy/code-reviewer` no admin do cluster. O kubelet faz a rotação, e a política de privacidade continua valendo ("até 6 meses").

### Retenção e apagamento no PostgreSQL

O SQLite tinha `secure_delete`, `VACUUM` e `wal_checkpoint`: um dado apagado sumia do arquivo na hora. O PostgreSQL não tem equivalente.

- **No banco vivo:** `DELETE` e `UPDATE` deixam a versão antiga da linha no arquivo até o autovacuum liberar o espaço, e os bytes só somem quando o espaço é reaproveitado.
- **No WAL e nos backups:** o `banco/pg` arquiva o WAL e faz backup diário no Garage, guardados por 14 dias. O que foi apagado continua nos backups por até 14 dias.
- **O que vale na prática:** o histórico de revisões sai do banco aos 12 meses (`PurgeEventsBefore`) e some dos backups até 14 dias depois. A política de privacidade (`web/src/views/PrivacyView.vue`) diz isso.
- **Segredos:** chegam ao banco já cifrados (AES-256-GCM, `AI_CONFIG_ENC_KEY`), então o WAL e os backups também só guardam a versão cifrada.
  - O `migrar-sqlite` recusa linhas de client em texto puro: elas iriam para o WAL e para os backups.

### Migração do SQLite (feita em 2026-12-17)

O comando [`tools/migrar-sqlite`](../tools/migrar-sqlite/main.go), num módulo Go à parte, copia o `reviewer.db` (esquema na versão 10) para um banco vazio, com os mesmos ids e os segredos ainda cifrados. Depois relê as duas pontas e decifra cada segredo com a chave:

```bash
cd tools/migrar-sqlite && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o migrar-sqlite .
# na vpsarm, com o serviço parado e uma cópia do reviewer.db:
DATABASE_URL="$(sudo k3s kubectl -n code-reviewer get secret code-reviewer-env -o jsonpath='{.data.DATABASE_URL}' | base64 -d)" \
AI_CONFIG_ENC_KEY="$(sudo k3s kubectl -n code-reviewer get secret code-reviewer-env -o jsonpath='{.data.AI_CONFIG_ENC_KEY}' | base64 -d)" \
  ./migrar-sqlite reviewer.db
```

**Rollback para o SQLite:** o banco antigo ficou intacto em `/opt/code-reviewer/data/reviewer.db`, na VM `code-reviewer`, com o binário antigo ao lado. Antes dos passos abaixo, suspenda as Kustomizations `flux-system/apps-code-reviewer` e `code-reviewer/code-reviewer` (`sudo k3s kubectl -n <ns> patch kustomization <nome> --type=merge -p '{"spec":{"suspend":true}}'`): senão o Flux recria a política e devolve o Deployment na reconciliação seguinte.
1. Apague a política que só aceita a imagem do GHCR, ou ela recusa o Deployment antigo (conferido com `--dry-run=server`):
   ```bash
   sudo k3s kubectl delete validatingadmissionpolicybinding code-reviewer-imagem-propria
   sudo k3s kubectl delete validatingadmissionpolicy code-reviewer-imagem-propria
   ```
   Depois reaplique o manifest do commit `4309686` (`git show 4309686:deploy/k8s/code-reviewer.yaml`), que roda o binário de `/opt/code-reviewer` com `hostPath`. Ele volta o namespace de `enforce: restricted` para só `warn`.
2. Devolva ao Secret o `DATABASE_PATH` (`./data/reviewer.db`) e o `CLIENTS_CONFIG_PATH` (`./clients.json`).
3. Volte o script de deploy antigo, guardado na VM: `sudo install -m 755 /usr/local/bin/code-reviewer-deploy.bak-binario /usr/local/bin/code-reviewer-deploy`.

**Quando apagar o SQLite antigo:** ele guarda dados que o expurgo de 12 meses não alcança mais. Depois de 30 dias estável no Postgres (até 2027-01-16), apague `/opt/code-reviewer/data/reviewer.db` e o binário antigo da VM, e tire esta seção de rollback.

O que foi gravado no Postgres depois da virada não volta para o SQLite.

**Como foi a virada (2026-12-17, cerca de 50 s fora do ar, das 12:14:27 às 12:15:18 UTC):**
1. Réplica zerada; o SQLite fechou limpo, sem WAL.
2. Cópia com `sqlite3 .backup` e `integrity_check` na VM `code-reviewer`, levada direto para a `vpsarm`.
3. `migrar-sqlite` para o `banco/pg`: 18.105 eventos, 1.743 claims, 4 clients, 5 usuários e 2 configs de IA, conferidos linha a linha.
4. `DATABASE_PATH` e `CLIENTS_CONFIG_PATH` saíram do Secret, e o manifest novo foi aplicado.
5. `reviewer` e `mergeye` responderam 200. O pod foi apagado com o nó isolado (`cordon`) e subiu em outro nó amd64.

---

## Pré-requisitos

- Ubuntu 24.04 (ou derivado)
- Acesso SSH com `sudo`
- Domínio gerenciado no Cloudflare com DNS apontando para o IP da VM
- Portas 80 e 443 abertas no firewall da rede (security list / NSG)

---

## 1. Preparar o servidor

```bash
sudo apt update && sudo apt upgrade -y
sudo apt install -y git curl ca-certificates gcc musl-dev openssl nginx
```

### Swap (obrigatório com 1 GB RAM)

Protege contra OOM durante o build do frontend.

```bash
sudo fallocate -l 1G /swapfile
sudo chmod 600 /swapfile
sudo mkswap /swapfile
sudo swapon /swapfile
echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab
```

---

## 2. Instalar Go

```bash
# x86_64
curl -OL https://go.dev/dl/go1.24.3.linux-amd64.tar.gz
sudo tar -C /usr/local -xzf go1.24.3.linux-amd64.tar.gz

# aarch64 (ARM64) — descomente se necessário
# curl -OL https://go.dev/dl/go1.24.3.linux-arm64.tar.gz
# sudo tar -C /usr/local -xzf go1.24.3.linux-arm64.tar.gz

echo 'export PATH=$PATH:/usr/local/go/bin' | sudo tee /etc/profile.d/go.sh
source /etc/profile.d/go.sh
go version
```

---

## 3. Instalar Node.js 22

Necessário apenas para o build do frontend. Pode ser removido após.

```bash
curl -fsSL https://deb.nodesource.com/setup_22.x | sudo -E bash -
sudo apt install -y nodejs
node -v   # v22.x
```

---

## 4. Clonar o repositório

```bash
sudo mkdir -p /opt/code-reviewer
sudo chown $USER:$USER /opt/code-reviewer

git clone https://github.com/paulofh/code-reviewer.git /opt/code-reviewer
cd /opt/code-reviewer
```

---

## 5. Build do frontend

```bash
cd /opt/code-reviewer/web
npm ci
npm run build
# saída em internal/transport/http/frontend/dist (embutida no binário Go)
cd /opt/code-reviewer
```

---

## 6. Build do binário

```bash
go mod download
CGO_ENABLED=1 go build -ldflags="-s -w" -o code-reviewer ./cmd/server
ls -lh code-reviewer   # ~20–30 MB com SPA embutida
```

---

## 7. Configurar variáveis de ambiente

```bash
cp .env.example .env
nano .env
```

Preencha os campos obrigatórios:

```env
APP_PORT=8080
APP_ENV=production

# Provider de IA: gemini ou chat_completions
AI_PROVIDER=gemini

# API Gemini generateContent
GEMINI_API_KEY=cole-sua-chave-gemini-aqui
GEMINI_MODEL=gemini-flash-latest
GEMINI_BASE_URL=https://generativelanguage.googleapis.com/v1beta

# Para AI_PROVIDER=chat_completions (Claude/OpenAI-compatible proxy):
# AI_BASE_URL=https://sua-api-de-ia.com
# AI_TOKEN=seu-token-aqui
# AI_MODEL=claude-sonnet-4
AI_TIMEOUT_SECONDS=120

# Preço por milhão de tokens (USD)
AI_PRICE_PER_M_INPUT_TOKENS=3.0
AI_PRICE_PER_M_OUTPUT_TOKENS=15.0

DATABASE_PATH=/opt/code-reviewer/data/reviewer.db
CLIENTS_CONFIG_PATH=/opt/code-reviewer/clients.json

DASHBOARD_USER=admin
DASHBOARD_PASSWORD=senha-forte-aqui
DASHBOARD_JWT_SECRET=cole-aqui-o-resultado-do-openssl

LOG_LEVEL=info
```

Gere o `DASHBOARD_JWT_SECRET`:

```bash
openssl rand -hex 32
```

---

## 8. Configurar clients de plataforma

```bash
cp clients.example.json clients.json
nano clients.json
```

Mantenha apenas as plataformas que você usa. Exemplo mínimo com GitHub:

```json
[
  {
    "name": "meu-github",
    "platform": "github",
    "base_url": "https://api.github.com",
    "token": "ghp_xxxxxxxxxxxxxxxxxxxx",
    "webhook_secret": "segredo-configurado-no-webhook",
    "username": "seu-usuario-github"
  }
]
```

O campo `name` define a URL do webhook: `POST /webhook/meu-github`.  
Na primeira inicialização com banco vazio, os clients deste arquivo são importados automaticamente.

---

## 9. Criar diretório de dados

```bash
mkdir -p /opt/code-reviewer/data
```

---

## 10. Serviço systemd

```bash
sudo adduser --system --group --home /var/lib/code-reviewer --shell /usr/sbin/nologin code-reviewer
sudo chown -R code-reviewer:code-reviewer /opt/code-reviewer/data
sudo chmod -R u=rwX,go= /opt/code-reviewer/data
sudo chown code-reviewer:code-reviewer /opt/code-reviewer/.env /opt/code-reviewer/clients.json
sudo chmod 600 /opt/code-reviewer/.env /opt/code-reviewer/clients.json
sudo nano /etc/systemd/system/code-reviewer.service
```

```ini
[Unit]
Description=Code Reviewer
After=network.target

[Service]
Type=simple
# Usuário sem sudo, dono de .env, clients.json e data/.
User=code-reviewer
WorkingDirectory=/opt/code-reviewer
EnvironmentFile=/opt/code-reviewer/.env
ExecStart=/opt/code-reviewer/code-reviewer
Restart=on-failure
RestartSec=5
StandardOutput=journal
StandardError=journal
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable code-reviewer
sudo systemctl start code-reviewer
sudo systemctl status code-reviewer
```

Verificar:

```bash
curl http://localhost:8080/healthz
# → 200 OK
```

---

## 11. Nginx — reverse proxy

Substitua `reviewer.seu-dominio.com` pelo seu subdomínio real.

```bash
sudo nano /etc/nginx/sites-available/code-reviewer
```

```nginx
server {
    listen 80;
    server_name reviewer.seu-dominio.com;

    # Só aceita tráfego do Cloudflare (conf.d/cloudflare.conf, abaixo)
    if ($is_cloudflare = 0) { return 444; }

    # Tamanho máximo de body — diffs grandes podem chegar a poucos KB
    client_max_body_size 2M;

    location / {
        proxy_pass         http://127.0.0.1:8080;
        proxy_http_version 1.1;

        proxy_set_header Host              $host;
        proxy_set_header X-Real-IP         $remote_addr;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # SSE (live feed do dashboard) — sem buffering
        proxy_set_header Connection        '';
        proxy_buffering                    off;
        proxy_cache                        off;
        proxy_read_timeout                 3600s;
    }
}
```

```bash
sudo ln -s /etc/nginx/sites-available/code-reviewer /etc/nginx/sites-enabled/

# Faixas do Cloudflare: o IP real só é aceito delas, e $is_cloudflare identifica quem chega direto no IP.
# O geo usa $realip_remote_addr, o par TCP real, antes da substituição feita pelo real_ip.
IPS="$(curl -fsS https://www.cloudflare.com/ips-v4) $(curl -fsS https://www.cloudflare.com/ips-v6)"
if [ "$(echo $IPS | wc -w)" -ge 20 ]; then
  { for ip in $IPS; do printf 'set_real_ip_from %s;\n' "$ip"; done
    printf 'real_ip_header CF-Connecting-IP;\n\n'
    printf 'geo $realip_remote_addr $is_cloudflare {\n    default 0;\n'
    for ip in $IPS; do printf '    %s 1;\n' "$ip"; done
    printf '}\n'
  } | sudo tee /etc/nginx/conf.d/cloudflare.conf >/dev/null
else
  echo 'lista do Cloudflare incompleta; conf.d/cloudflare.conf não foi alterado'
fi
sudo nginx -t
sudo systemctl reload nginx
```

---

## 12. Cloudflare — DNS e SSL

### 12.1 Registro DNS

No painel Cloudflare do seu domínio:

1. **DNS → Records → Add record**
2. Tipo: `A`
3. Name: `reviewer` (ou o subdomínio que preferir)
4. IPv4 address: IP público da VM
5. Proxy status: **Proxied** (nuvem laranja — obrigatório para o SSL funcionar)

### 12.2 Modo SSL

**SSL/TLS → Overview → Encryption mode:** selecione **Flexible**

> **Flexible** = Cloudflare ↔ usuário em HTTPS; Cloudflare ↔ VM em HTTP.  
> Funciona porque a VM não tem certificado próprio. O tráfego interno à rede da VM já é privado.

### 12.3 Regras de cache (opcional mas recomendado)

**Rules → Cache Rules → Create rule:**

- Expressão: `(http.host eq "reviewer.seu-dominio.com")`
- Cache status: **Bypass**

Isso evita que o Cloudflare cache respostas da API ou do SSE.

### 12.4 Verificar

```bash
curl https://reviewer.seu-dominio.com/healthz
# → 200 OK
```

---

## 13. Firewall interno da VM

As portas 80 e 443 ficam abertas na security list da rede e nas regras `iptables` da imagem. Quem restringe ao Cloudflare é o Nginx, pelo `$is_cloudflare` da seção 11. Não instale o `ufw` em VMs da Oracle: ele pode entrar em conflito com as regras da imagem e bloquear o acesso.

Depois de cadastrar um site novo neste servidor, inclua `if ($is_cloudflare = 0) { return 444; }` no bloco dele. Para conferir de fora, os acessos diretos pelo IP não devem responder (`000`), e o domínio deve dar 200:

```bash
curl -s -m 8 -H 'Host: <dominio-do-painel>' -o /dev/null -w '%{http_code}\n' http://<ip-do-servidor>/healthz
curl -sk -m 8 --resolve <dominio-do-painel>:443:<ip-do-servidor> -o /dev/null -w '%{http_code}\n' https://<dominio-do-painel>/healthz
curl -s -m 8 -o /dev/null -w '%{http_code}\n' http://<ip-do-servidor>:8080/healthz
curl -s -m 8 -o /dev/null -w '%{http_code}\n' https://<dominio-do-painel>/healthz   # 200
```

As faixas do Cloudflare mudam raramente; se mudarem, gere `conf.d/cloudflare.conf` de novo.

A porta 8080 **não deve ser aberta** — o acesso externo passa exclusivamente pelo Nginx.

---

## 14. Liberar espaço após o build

Go e Node não são necessários em runtime.

```bash
sudo apt remove -y nodejs
sudo rm -rf /usr/local/go ~/go /opt/code-reviewer/web/node_modules
sudo apt autoremove -y
```

---

## 15. Configurar webhooks nas plataformas

Use o domínio completo com HTTPS em todas as plataformas.

### GitHub

1. Repositório → **Settings → Webhooks → Add webhook**
2. **Payload URL:** `https://reviewer.seu-dominio.com/webhook/<nome-do-client>`
3. **Content type:** `application/json`
4. **Secret:** valor de `webhook_secret` no `clients.json`
5. **Events:** selecione **Let me select individual events** → marque apenas **Pull requests**

### GitLab

1. Projeto → **Settings → Webhooks**
2. **URL:** `https://reviewer.seu-dominio.com/webhook/<nome-do-client>`
3. **Secret token:** valor de `webhook_secret` no `clients.json`
4. **Trigger:** marque apenas **Merge request events**

### Gitea

1. Repositório → **Settings → Webhooks → Add Webhook**
2. **Target URL:** `https://reviewer.seu-dominio.com/webhook/<nome-do-client>`
3. **Secret:** valor de `webhook_secret` no `clients.json`
4. **Trigger On:** Pull Request

---

## 16. Monitoramento e manutenção

```bash
# Health check
curl https://reviewer.seu-dominio.com/healthz

# Logs em tempo real
sudo journalctl -u code-reviewer -f

# Uso de memória
ps aux | grep code-reviewer

# Tamanho do banco
du -sh /opt/code-reviewer/data/

# Reiniciar após alterar .env
sudo systemctl restart code-reviewer
```

### Deploy automático pelo GitHub Actions

Descrito na seção "Produção atual: cluster k3s", acima. Como montar do zero:

1. **No `infra-k3s`:** `apps/code-reviewer/` e a Kustomization `apps-code-reviewer` em `flux/sync.yaml`. Na `vpsarm`, crie os Secrets `code-reviewer-env` e `ghcr-code-reviewer`.
2. **O branch `producao`:** só com a pasta `k8s/` de um commit do `main`, e nunca a partir do `main` inteiro (o primeiro avanço do CI tiraria o `.github/` e poderia ser recusado):
   ```bash
   git fetch origin
   M=$(git rev-parse origin/main)
   arvore=$(printf '040000 tree %s\tk8s\n' "$(git rev-parse "$M:k8s")" | git mktree)
   c=$(git commit-tree "$arvore" -m "producao: k8s/ de main ${M:0:7}")
   git push origin "$c:refs/heads/producao"
   ```
3. **Kubeconfig do deploy:** gere `~cr-deploy/.kube/code-reviewer-deploy.yaml` com o token do Secret `code-reviewer-deploy-token`, como faz o `k8s/kubeconfig-deploy.sh` do repositório do pad.
4. **Na VM do deploy (`147.15.56.190`):**
   - instale o script (troque `<ref>` pela branch; depois do merge, é `main`):
     ```bash
     curl -fsSL -o /tmp/cr-deploy.sh https://raw.githubusercontent.com/PauloFH/code-reviewer/<ref>/deploy/code-reviewer-deploy.sh \
       && sudo install -o root -g root -m 755 /tmp/cr-deploy.sh /usr/local/bin/code-reviewer-deploy
     rm -f /tmp/cr-deploy.sh
     ```
   - ele precisa de `curl` e `kubectl`.
5. **A chave do CI:** fica em `/etc/ssh/authorized_keys.d/cr-deploy`, de root, com `restrict,command="/usr/local/bin/code-reviewer-deploy"`.
6. **No GitHub:** segredos `DEPLOY_SSH_KEY`, `DEPLOY_KNOWN_HOSTS` e `DEPLOY_TARGET` e a variável `DEPLOY_PORT`, todos no ambiente `production` (só `main`, com a sua aprovação), mais o `CI_GIT_TOKEN` e o `GHCR_TOKEN` do repositório.
   - O `ARTIFACT_KEY` e o `BUILD_RUNNER` não são mais usados e podem ser apagados.

O script é de root e não se atualiza pelo deploy: se `deploy/code-reviewer-deploy.sh` mudar, reinstale-o.

**PRs:** o CI testa todo PR do próprio repositório. Só publica a imagem com o rótulo `publicar-imagem`, e nunca faz deploy. PR de fork não recebe segredos: roda só o front.

Limites:

- **Código aprovado:** ao aprovar um deploy, a imagem roda com o `DATABASE_URL` e a `AI_CONFIG_ENC_KEY`. A barreira é a sua aprovação. Depois de um deploy malicioso, `git revert` não basta: troque os segredos e a senha do banco.
- **Token do SDK:** continua como segredo do CI, ao alcance do código do commit nos jobs de teste e de imagem.
- **`GHCR_TOKEN`:** um token clássico com `write:packages` vale para todos os pacotes da conta, não só este. Quem o obtiver pode sobrescrever as imagens do pad e do kompraki também. Um token de escopo fino por pacote resolveria, mas o GHCR ainda não aceita token fino para push.
- **Validade dos tokens:** o `GHCR_TOKEN` e o de leitura do cluster (Secret `ghcr-code-reviewer`) expiram na data escolhida ao criá-los, e a expiração não avisa. Sem o `GHCR_TOKEN`, o job da imagem falha. Sem o de leitura, o pod só não sobe quando cai num nó que ainda não tem a imagem em cache. Anote as datas e troque os dois antes delas, com os comandos da seção acima.
- **Chave de deploy:** quem a obtiver só consegue esperar uma versão e conferir o `/healthz`; ela não muda nada no cluster. Ela só existe no ambiente `production`.
- **Branch `producao`:** é o que vai ao ar. Quem tem escrita no repositório pode avançá-lo sem passar pela aprovação; um ruleset que barre apagar e force-push, como o do pad, evita ao menos que o histórico seja reescrito.

---

## 17. Retenção de logs (política de privacidade)

A política em `/privacidade` declara **6 meses** para os logs de acesso do Nginx (IP, data, URL) e para os
logs do serviço no journald (as linhas `web vital` trazem o usuário do painel). O padrão do Ubuntu guarda o
Nginx por só 14 dias e o journald por tamanho, não por prazo; ajuste os dois para bater com a política.
A imagem Ubuntu da Oracle Cloud vem **sem o pacote `logrotate`**: sem ele, o `/etc/logrotate.d/nginx` nunca
roda e o `access.log` cresce para sempre. O journald da VM ainda tem `SystemMaxUse=200M`
(`/etc/systemd/journald.conf.d/99-limit.conf`), que corta antes dos 6 meses — por isso a política diz "até 6 meses".

```bash
sudo apt-get install -y logrotate   # liga o logrotate.timer diário

# Nginx: rotação diária, 183 arquivos (~6 meses), comprimidos. Backup fora de /etc/logrotate.d,
# senão o logrotate lê a cópia como configuração duplicada e aborta.
sudo cp -a /etc/logrotate.d/nginx /var/backups/logrotate-nginx.bak
sudo sed -i -e 's/^\s*rotate .*/\trotate 183/' -e 's/^\s*weekly/\tdaily/' /etc/logrotate.d/nginx
sudo logrotate -d /etc/logrotate.d/nginx   # confere sem rodar

# journald: apaga o que passar de 6 meses (vale para todos os logs da VM)
sudo mkdir -p /etc/systemd/journald.conf.d
printf '[Journal]\nMaxRetentionSec=6month\n' | sudo tee /etc/systemd/journald.conf.d/retencao.conf
sudo systemctl restart systemd-journald
```

Mudou um prazo aqui? Mude também em `web/src/views/PrivacyView.vue`. O histórico de revisões no banco já é
apagado sozinho após 12 meses (`PurgeEventsBefore`, em `cmd/server/main.go`), e some dos backups do Postgres até 14 dias depois.

---

## Consumo de recursos esperado

| Recurso | Em repouso |
|---|---|
| RAM (Go) | ~40–80 MB |
| RAM (Nginx) | ~5–10 MB |
| CPU | ~0% (pico durante chamada à IA) |
| Disco — binário | ~25 MB |
| Banco (PostgreSQL do cluster) | cresce com o volume de reviews |

---

## Resolução de problemas

| Sintoma | Verificação |
|---|---|
| `502 Bad Gateway` | `sudo systemctl status code-reviewer` — serviço caiu |
| SSE desconectando | Confirme `proxy_buffering off` e `proxy_read_timeout 3600s` no Nginx |
| Webhook retorna 404 | Nome do client na URL não corresponde ao `name` no `clients.json` |
| Webhook retorna 401 | `webhook_secret` no `clients.json` difere do configurado na plataforma |
| Dashboard sem dados | Verifique `DASHBOARD_PASSWORD` e `DASHBOARD_JWT_SECRET` no `.env` |
| Cloudflare erro 525 | Mude SSL mode para **Flexible** (a VM não tem certificado próprio) |
