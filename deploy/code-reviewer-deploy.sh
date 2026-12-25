#!/usr/bin/env bash
# Único comando da chave SSH do CI (forced command, restrict,command="..." em
# /etc/ssh/authorized_keys.d/cr-deploy). Instalado fora de qualquer diretório gravável pelo deploy,
# em /usr/local/bin/code-reviewer-deploy. Quem aplica a imagem é o Flux (infra-k3s/apps/code-reviewer/
# gitops.yaml); a chave não manda código, manifest nem imagem para a VPS, e quem a roubar só consegue
# esperar uma versão e conferir se o serviço responde.
#
#   esperar sha256:<digest>  espera o Deployment fixar esse digest, o rollout terminar, todo pod rodar
#                            essa imagem e o /healthz público responder. Só lê (get/list/watch da
#                            conta code-reviewer-deploy).
#   conferir                 o /healthz público responde.
set -euo pipefail
export LC_ALL=C

IMAGE_REPO="${IMAGE_REPO:-ghcr.io/paulofh/code-reviewer}"
# Pela internet, como um usuário: passa pelo Cloudflare, pela entrada única e pelo Service.
HEALTH_URL="${HEALTH_URL:-https://reviewer.pauloholanda.com.br/healthz}"
KUBECONFIG_DEPLOY="${KUBECONFIG_DEPLOY:-$HOME/.kube/code-reviewer-deploy.yaml}"
# Segundos que o esperar aguarda a versão entrar: até 1 min para o Flux ler o producao, até 90 s
# para o pod antigo drenar (Recreate) e o tempo de baixar a imagem num nó que ainda não a tem.
ESPERA="${CR_ESPERA:-480}"

k() { kubectl --kubeconfig "$KUBECONFIG_DEPLOY" -n code-reviewer "$@"; }

healthy() {
  if curl -fsS -o /dev/null --retry 15 --retry-delay 2 --retry-all-errors --max-time 5 "$HEALTH_URL"; then
    return 0
  fi
  echo "erro: $HEALTH_URL não respondeu" >&2
  # a conta do deploy não lê logs (podem ter dados dos MRs): o estado dos pods basta para o diagnóstico
  k get pods -l app=code-reviewer -o wide >&2 || true
  return 1
}

# A versão entrou quando o Deployment fixa este digest, o rollout dele terminou e todo pod do
# code-reviewer roda este digest (o imageID do pod é o digest que o nó baixou).
entrou() {
  local imagem pods p
  imagem="$(k get deploy code-reviewer -o 'jsonpath={.spec.template.spec.containers[0].image}')" || return 1
  [ "$imagem" = "$IMAGE_REPO@$1" ] || return 1
  k rollout status deploy/code-reviewer --timeout=5s >/dev/null 2>&1 || return 1
  # nome=imageID por pod: um pod que ainda não baixou a imagem fica "nome=" e não passa
  pods="$(k get pods -l app=code-reviewer -o 'jsonpath={range .items[*]}{.metadata.name}={.status.containerStatuses[0].imageID}{"\n"}{end}')" || return 1
  [ -n "$pods" ] || return 1
  for p in $pods; do
    case "$p" in
    *"@$1") ;;
    *) return 1 ;;
    esac
  done
}

request="${SSH_ORIGINAL_COMMAND:-}"
if [[ "$request" =~ ^esperar\ (sha256:[0-9a-f]{64})$ ]]; then
  # o digest só é comparado com o cluster, nunca executado
  digest="${BASH_REMATCH[1]}"
  fim=$(($(date +%s) + ESPERA))
  until entrou "$digest"; do
    if [ "$(date +%s)" -ge "$fim" ]; then
      echo "erro: a versão $digest não entrou em ${ESPERA}s: veja a Kustomization code-reviewer/code-reviewer no cluster" >&2
      k get deploy code-reviewer -o 'jsonpath={.spec.template.spec.containers[0].image}{"\n"}' >&2 || true
      k get pods -l app=code-reviewer -o wide >&2 || true
      exit 1
    fi
    sleep 5
  done
  echo "no ar: $IMAGE_REPO@$digest"
  healthy
elif [ "$request" = conferir ]; then
  healthy
else
  echo "comando não permitido" >&2
  exit 2
fi
