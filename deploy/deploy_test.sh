#!/usr/bin/env bash
# Exercita code-reviewer-deploy.sh com git real e kubectl/curl falsos.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/code-reviewer-deploy.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t

fail() { echo "FALHOU: $1" >&2; exit 1; }

log="$tmp/calls.log"
mkdir "$tmp/bin" "$tmp/state"
# kubectl falso: guarda a imagem do Deployment em $tmp/imagem; o rollout falha se $tmp/rollout existir.
# Escreve na saída como o de verdade, para a queda da conexão SSH ser sentida. Com $tmp/avanca, o main
# ganha um commit no meio do deploy (logo depois de lida a imagem atual).
cat > "$tmp/bin/kubectl" <<EOF
#!/bin/sh
echo "kubectl args=\$*" >> "$log"
case "\$*" in
  *" get deploy code-reviewer "*)
    cat "$tmp/imagem"
    if [ -e "$tmp/avanca" ]; then
      rm -f "$tmp/avanca"
      git -C "$tmp/dev" commit -q --allow-empty -m outro && git -C "$tmp/dev" push -q origin main
    fi ;;
  *" set image deploy/code-reviewer code-reviewer="*) for a; do :; done; echo "\${a#code-reviewer=}" > "$tmp/imagem" ;;
  *" rollout status "*) echo 'deployment "code-reviewer" successfully rolled out'; [ ! -e "$tmp/rollout" ] ;;
esac
EOF
# curl falso: falha com o código de $tmp/health, se existir, ou quando a imagem no ar é a de $tmp/ruim.
cat > "$tmp/bin/curl" <<EOF
#!/bin/sh
echo "curl args=\$*" >> "$log"
[ -e "$tmp/health" ] && exit "\$(cat "$tmp/health")"
[ -e "$tmp/ruim" ] && [ "\$(cat "$tmp/imagem")" = "\$(cat "$tmp/ruim")" ] && exit 7
exit 0
EOF
chmod +x "$tmp/bin/kubectl" "$tmp/bin/curl"

git init -q --bare -b main "$tmp/remote.git"
git clone -q "$tmp/remote.git" "$tmp/dev" 2>/dev/null
git -C "$tmp/dev" switch -qc main 2>/dev/null || true
git -C "$tmp/dev" commit -q --allow-empty -m antigo
antigo="$(git -C "$tmp/dev" rev-parse HEAD)"
git -C "$tmp/dev" commit -q --allow-empty -m novo
git -C "$tmp/dev" push -q origin main
sha="$(git -C "$tmp/dev" rev-parse HEAD)"

repo=ghcr.io/paulofh/code-reviewer
v1="sha256:$(printf v1 | sha256sum | cut -d' ' -f1)"
v2="sha256:$(printf v2 | sha256sum | cut -d' ' -f1)"
echo "$repo@$v1" > "$tmp/imagem"

run() {
  SSH_ORIGINAL_COMMAND="$1" STATE_DIR="$tmp/state" REPO_URL="$tmp/remote.git" PATH="$tmp/bin:$PATH" \
    bash "$script" >/dev/null 2>&1
}
imagem() { cat "$tmp/imagem"; }

nl=$'\n'
for bad in '' main "$sha" "$sha abc" "$sha ${v2#sha256:}" "$sha $v2 extra" "$sha; rm -rf / $v2" '$(id)' \
  "$sha $v2$nl" "$nl$sha $v2" "${sha%?}á $v2" "$sha sha256:${v2:8:10}" "$sha ghcr.io/outro/imagem@$v2" "$sha ${v2^^}"; do
  if run "$bad"; then fail "aceitou entrada inválida: $bad"; fi
done
[ ! -e "$log" ] || fail "entrada inválida executou comandos"
[ "$(imagem)" = "$repo@$v1" ] || fail "entrada inválida trocou a imagem"

# CI atrasado ou re-run de um commit superado não regride a produção.
run "$antigo $v2" || fail "commit superado deveria sair sem erro"
[ ! -e "$log" ] || fail "commit superado executou comandos"

# Deploy válido: troca só a imagem, espera o rollout e confere o /healthz por último.
run "$sha $v2" || fail "deploy válido falhou"
[ "$(imagem)" = "$repo@$v2" ] || fail "imagem não foi trocada"
grep -q "^kubectl args=--kubeconfig .* -n code-reviewer set image deploy/code-reviewer code-reviewer=$repo@$v2$" "$log" || fail "set image ausente"
[ "$(grep -o 'set image\|rollout status' "$log" | tr '\n' ' ')" = 'set image rollout status ' ] || fail "rollout fora de ordem"
tail -n1 "$log" | grep -q '^curl .*/healthz' || fail "health check não foi o último passo"
[ "$(cat "$tmp/state/versao-ativa")" = "$sha $repo@$v2" ] || fail "versão ativa registrada errado"

# Mesma imagem de novo (re-run): não reinicia o pod.
: > "$log"
run "$sha $v2" || fail "re-run da mesma imagem falhou"
! grep -q 'set image' "$log" || fail "re-run da mesma imagem reiniciou o pod"
grep -q '^curl .*/healthz' "$log" || fail "re-run da mesma imagem não conferiu o /healthz"

# Mesma imagem, mas fora do ar: o re-run não pode dar sucesso.
: > "$log"
printf '7' > "$tmp/health"
if run "$sha $v2"; then fail "re-run deu sucesso com o serviço fora do ar"; fi
! grep -q 'set image' "$log" || fail "re-run com o serviço fora do ar trocou a imagem"
rm -f "$tmp/health"

# Imagem nova que não fica saudável: volta à anterior, espera o rollout dela e confere que ficou de pé.
git -C "$tmp/dev" commit -q --allow-empty -m v3
git -C "$tmp/dev" push -q origin main
sha3="$(git -C "$tmp/dev" rev-parse HEAD)"
v3="sha256:$(printf v3 | sha256sum | cut -d' ' -f1)"
: > "$log"
echo "$repo@$v3" > "$tmp/ruim"
if run "$sha3 $v3"; then fail "deploy passou com health check falhando"; fi
[ "$(imagem)" = "$repo@$v2" ] || fail "não voltou à imagem anterior"
[ "$(grep -c 'set image' "$log")" = 2 ] || fail "não reaplicou a imagem anterior"
[ "$(grep -c 'rollout status' "$log")" = 2 ] || fail "o rollback não esperou o rollout"
tail -n1 "$log" | grep -q '^curl .*/healthz' || fail "o rollback não conferiu o /healthz no fim"
saida="$(SSH_ORIGINAL_COMMAND="$sha3 $v3" STATE_DIR="$tmp/state" REPO_URL="$tmp/remote.git" PATH="$tmp/bin:$PATH" \
  bash "$script" 2>&1 || true)"
grep -q 'rollback verificado' <<< "$saida" || fail "o rollback saudável não foi reconhecido"
rm -f "$tmp/ruim"

# Rollout que não termina (pod recusado ou sem subir): também volta.
rm -f "$tmp/health"
: > "$log"
touch "$tmp/rollout"
if run "$sha3 $v3"; then fail "deploy passou com o rollout falhando"; fi
[ "$(imagem)" = "$repo@$v2" ] || fail "rollout falho não voltou à imagem anterior"
rm -f "$tmp/rollout"

# Conexão SSH caindo durante o deploy de uma imagem ruim: o pipe fecha depois da primeira linha, as
# escritas seguintes falham, e o rollback ainda precisa acontecer até o fim.
printf '7' > "$tmp/health"
: > "$log"
SSH_ORIGINAL_COMMAND="$sha3 $v3" STATE_DIR="$tmp/state" REPO_URL="$tmp/remote.git" PATH="$tmp/bin:$PATH" \
  bash "$script" 2>&1 | head -n 1 > /dev/null || true # o código de saída é o do rollback; o que vale é o estado abaixo
sleep 1 # o script segue sozinho depois que o leitor sai
[ "$(imagem)" = "$repo@$v2" ] || fail "conexão perdida impediu a volta à imagem anterior"
[ "$(grep -c 'set image' "$log")" = 2 ] || fail "conexão perdida interrompeu o rollback"
rm -f "$tmp/health"

# O main anda enquanto o deploy lê a imagem atual: a imagem antiga não entra.
: > "$log"
touch "$tmp/avanca"
run "$sha3 $v3" || fail "deploy superado no meio deveria sair sem erro"
! grep -q 'set image' "$log" || fail "deploy superado no meio trocou a imagem"
[ "$(imagem)" = "$repo@$v2" ] || fail "deploy superado no meio mudou a produção"

echo "deploy_test: ok"
