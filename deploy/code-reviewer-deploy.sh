#!/usr/bin/env bash
# Único comando da chave SSH do CI (forced command). Recebe "<commit> sha256:<digest>" e troca a
# imagem do Deployment pela ghcr.io/paulofh/code-reviewer desse digest. Não recebe arquivo nenhum.
# Instalado fora de qualquer diretório gravável pelo deploy, em /usr/local/bin.
set -euo pipefail
export LC_ALL=C
umask 077
# Se a conexão SSH cair, o script ainda precisa terminar a verificação e o rollback.
trap '' PIPE HUP

IMAGE_REPO="${IMAGE_REPO:-ghcr.io/paulofh/code-reviewer}"
# Pela internet, como um usuário: passa pelo Cloudflare, pela entrada única e pelo Service.
HEALTH_URL="${HEALTH_URL:-https://reviewer.pauloholanda.com.br/healthz}"
REPO_URL="${REPO_URL:-https://github.com/PauloFH/code-reviewer.git}"
STATE_DIR="${STATE_DIR:-$HOME/.code-reviewer-deploy}"
# Conta code-reviewer-deploy (deploy/k8s/code-reviewer.yaml): só troca a imagem deste Deployment.
KUBECONFIG_DEPLOY="${KUBECONFIG_DEPLOY:-$HOME/.kube/code-reviewer-deploy.yaml}"

request="${SSH_ORIGINAL_COMMAND:-}"
if [[ ! "$request" =~ ^([0-9a-f]{40})\ (sha256:[0-9a-f]{64})$ ]]; then
  echo "erro: esperado '<commit> sha256:<digest>'" >&2
  exit 2
fi
commit="${BASH_REMATCH[1]}"
image="$IMAGE_REPO@${BASH_REMATCH[2]}"

mkdir -p "$STATE_DIR"
cd "$STATE_DIR"
exec 9>lock
flock -w 600 9

# Rollback é por git revert: um CI atrasado ou re-run nunca regride a produção.
head_sha="$(git ls-remote "$REPO_URL" refs/heads/main | cut -f1)"
if [ -z "$head_sha" ]; then
  echo "erro: não foi possível ler o main em $REPO_URL" >&2
  exit 5
fi
if [ "$commit" != "$head_sha" ]; then
  echo "ignorado: $commit foi superado por $head_sha"
  exit 0
fi

k() { kubectl --kubeconfig "$KUBECONFIG_DEPLOY" -n code-reviewer "$@"; }
anterior="$(k get deploy code-reviewer -o 'jsonpath={.spec.template.spec.containers[0].image}')"
healthy() { curl -fsS -o /dev/null --retry 15 --retry-delay 2 --retry-all-errors --max-time 5 "$HEALTH_URL"; }
# Re-run com a imagem que já está no Deployment: não reinicia nada, mas só dá sucesso se ela estiver de pé.
if [ "$anterior" = "$image" ]; then
  if k rollout status deploy/code-reviewer --timeout=300s && healthy; then
    echo "nada a fazer: $image já está no ar e saudável"
    exit 0
  fi
  echo "erro: $image já está no Deployment, mas não está saudável" >&2
  exit 7
fi

# Confere de novo logo antes de trocar: o main pode ter andado enquanto lia a imagem atual.
if [ "$(git ls-remote "$REPO_URL" refs/heads/main | cut -f1)" != "$commit" ]; then
  echo "ignorado: $commit foi superado durante o deploy"
  exit 0
fi

# A partir daqui, nenhuma falha pode encerrar o script antes do rollback.
set +e
# Recreate: o pod antigo sai (drena as revisões por até 90 s) antes do novo subir.
aplicar() {
  k set image deploy/code-reviewer "code-reviewer=$1" &&
    k rollout status deploy/code-reviewer --timeout=300s
}
if aplicar "$image" && healthy; then
  printf '%s %s\n' "$commit" "$image" > versao-ativa
  echo "deploy concluído: $commit $image"
  exit 0
fi

echo "erro: o serviço não subiu com $image; voltando a $anterior" >&2
if aplicar "$anterior" && healthy; then
  echo "rollback verificado: $anterior" >&2
else
  echo "erro: o rollback também falhou; confira com kubectl -n code-reviewer get pods" >&2
fi
exit 6
