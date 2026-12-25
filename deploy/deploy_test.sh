#!/usr/bin/env bash
# Exercita code-reviewer-deploy.sh (o comando forçado da chave do CI) com kubectl, curl e sleep falsos:
# só as ações conhecidas passam, e todas só leem o cluster.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/code-reviewer-deploy.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FALHOU: $1" >&2; exit 1; }

log="$tmp/calls.log"
mkdir "$tmp/bin"
# O cluster visto pela conta code-reviewer-deploy: a imagem do Deployment ($tmp/imagem), o rollout
# (pendente se $tmp/rollout existir) e os pods, como linhas nome=imageID. Nas primeiras $tmp/troca-em
# leituras os pods mostram $tmp/pods-antes (o Flux ainda não aplicou), depois $tmp/pods.
cat > "$tmp/bin/kubectl" <<EOF
#!/bin/sh
echo "kubectl args=\$*" >> "$log"
case "\$*" in
  *" get deploy code-reviewer "*) cat "$tmp/imagem" ;;
  *" rollout status deploy/code-reviewer "*) [ ! -e "$tmp/rollout" ] ;;
  *" get pods "*"jsonpath="*)
    n=\$(cat "$tmp/pods-n" 2>/dev/null || echo 0)
    echo \$((n + 1)) > "$tmp/pods-n"
    if [ "\$n" -lt "\$(cat "$tmp/troca-em" 2>/dev/null || echo 0)" ]; then cat "$tmp/pods-antes"; else cat "$tmp/pods"; fi ;;
  *" get pods "*) echo "code-reviewer-1 Running" ;;
  *) exit 1 ;; # trocar imagem, aplicar, escalar ou apagar não são do comando forçado
esac
EOF
# curl falso: falha enquanto $tmp/health existir.
cat > "$tmp/bin/curl" <<EOF
#!/bin/sh
echo "curl args=\$*" >> "$log"
[ ! -e "$tmp/health" ]
EOF
# o laço do esperar não precisa esperar de verdade
printf '#!/bin/sh\nexit 0\n' > "$tmp/bin/sleep"
chmod +x "$tmp/bin/kubectl" "$tmp/bin/curl" "$tmp/bin/sleep"

repo=ghcr.io/paulofh/code-reviewer
v1="sha256:$(printf v1 | sha256sum | cut -d' ' -f1)"
v2="sha256:$(printf v2 | sha256sum | cut -d' ' -f1)"

# estado do cluster: Deployment e pod no v2, rollout terminado, serviço de pé
no_ar() {
  rm -f "$tmp/rollout" "$tmp/health" "$tmp/pods-n" "$tmp/troca-em"
  echo "$repo@$v2" > "$tmp/imagem"
  echo "code-reviewer-1=$repo@$v2" > "$tmp/pods"
  : > "$log"
}
run() { SSH_ORIGINAL_COMMAND="$1" PATH="$tmp/bin:$PATH" bash "$script" 2>&1; }
# só get e rollout status: o comando forçado nunca muda o cluster
so_leitura() {
  local outros
  outros="$(grep '^kubectl ' "$log" | grep -v ' get \| rollout status ' || true)"
  [ -z "$outros" ] || fail "$1: rodou mais que leitura: $outros"
}

nl=$'\n'
no_ar
# inclui o formato antigo "<commit> <digest>", que a chave não aceita mais
for bad in '' id deploy 'conferir x' 'conferir && id' "conferir$nl" "$v2" "$(printf '%040d' 0) $v2" \
  esperar 'esperar ' 'esperar sha256:' "esperar ${v2#sha256:}" "esperar ${v2%?}" "esperar ${v2}0" \
  "esperar $v2; id" "esperar $v2$nl" "esperar $v2${nl}id" "${nl}esperar $v2" 'esperar $(id)' \
  "esperar ${v2^^}" "esperar  $v2" "esperar sha512:${v2#sha256:}" "esperar $repo@$v2" "esperar $v2 $v1"; do
  if saida="$(run "$bad")"; then fail "aceitou entrada inválida: $bad"; fi
  grep -q 'comando não permitido' <<< "$saida" || fail "entrada inválida sem a mensagem: $bad"
done
[ ! -s "$log" ] || fail "entrada inválida executou comandos: $(cat "$log")"

# conferir: só o /healthz
no_ar
run conferir >/dev/null || fail "conferir falhou"
grep -q '^curl .*/healthz' "$log" || fail "conferir não chamou o /healthz"
! grep -q '^kubectl ' "$log" || fail "conferir com o serviço de pé leu o cluster"
no_ar
touch "$tmp/health"
if run conferir >/dev/null; then fail "conferir deu sucesso com o serviço fora do ar"; fi
so_leitura "conferir fora do ar"

# esperar: a versão já no ar
no_ar
saida="$(run "esperar $v2")" || fail "esperar com a versão no ar falhou: $saida"
grep -q "no ar: $repo@$v2" <<< "$saida" || fail "esperar não disse o que entrou: $saida"
grep -q 'rollout status deploy/code-reviewer' "$log" || fail "esperar não conferiu o rollout"
tail -n1 "$log" | grep -q '^curl .*/healthz' || fail "o /healthz não foi o último passo"
so_leitura "esperar no ar"

# esperar: o pod novo só aparece depois de algumas voltas
no_ar
echo "code-reviewer-1=$repo@$v1" > "$tmp/pods-antes"
echo 3 > "$tmp/troca-em"
saida="$(run "esperar $v2")" || fail "esperar não viu a versão entrar: $saida"
[ "$(grep -c 'jsonpath={range' "$log")" = 4 ] || fail "leu os pods $(grep -c 'jsonpath={range' "$log") vezes, esperava 4"
so_leitura "esperar com o Flux atrasado"

# esperar desiste sem conferir o /healthz (CR_ESPERA=0: uma volta só)
desiste() {
  local nome="$1"
  if saida="$(CR_ESPERA=0 run "esperar $v2")"; then fail "$nome: esperar deu sucesso"; fi
  grep -q 'não entrou' <<< "$saida" || fail "$nome: sem a mensagem de desistência: $saida"
  ! grep -q 'no ar' <<< "$saida" || fail "$nome: disse que entrou"
  ! grep -q '^curl ' "$log" || fail "$nome: conferiu o /healthz de uma versão que não entrou"
  so_leitura "$nome"
}
no_ar; echo "$repo@$v1" > "$tmp/imagem"; desiste "o Deployment fixa outro digest"
no_ar; echo "$repo:main" > "$tmp/imagem"; desiste "o Deployment usa uma tag"
no_ar; echo "ghcr.io/outro/imagem@$v2" > "$tmp/imagem"; desiste "o Deployment usa outra imagem"
no_ar; touch "$tmp/rollout"; desiste "o rollout não terminou"
no_ar; echo "code-reviewer-1=$repo@$v1" > "$tmp/pods"; desiste "o pod ainda roda a versão velha"
no_ar; echo "code-reviewer-1=" > "$tmp/pods"; desiste "o pod ainda não baixou a imagem"
no_ar; printf 'code-reviewer-1=%s\ncode-reviewer-2=%s\n' "$repo@$v2" "$repo@$v1" > "$tmp/pods"; desiste "um dos pods é da versão velha"
no_ar; : > "$tmp/pods"; desiste "nenhum pod"

# esperar: entrou, mas o serviço não responde
no_ar
touch "$tmp/health"
if saida="$(run "esperar $v2")"; then fail "esperar deu sucesso com o serviço fora do ar"; fi
grep -q 'não respondeu' <<< "$saida" || fail "esperar fora do ar sem diagnóstico: $saida"
so_leitura "esperar fora do ar"

echo "deploy_test: ok"
