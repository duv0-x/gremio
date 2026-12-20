#!/bin/bash
# Prueba deploy/gremio-update con curl y systemctl simulados. Requiere Linux, root y el usuario de servicio
# (en CI: `sudo useradd --system gremio && sudo deploy/test/gremio-update_test.sh`).
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
updater="$here/../gremio-update"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export FIXTURES="$work/fixtures" GREMIO_DIR="$work/gremio" GREMIO_READY_TRIES=2 GREMIO_READY_URL=http://127.0.0.1:1/readyz
mkdir -p "$FIXTURES" "$work/bin" "$GREMIO_DIR/data"
fail() { echo "FALLA: $*" >&2; exit 1; }

# Stubs: curl sirve fixtures locales y /readyz falla si el binario instalado dice "broken"; systemctl solo registra.
cat > "$work/bin/curl" <<'STUB'
#!/bin/bash
out=""; url=""
while [ $# -gt 0 ]; do case "$1" in -o) out=$2; shift 2 ;; -*) shift ;; *) url=$1; shift ;; esac; done
case "$url" in
  */readyz)
    if grep -q broken "$GREMIO_DIR/gremio"; then
      # El binario roto alcanzó a migrar la base antes de fallar.
      echo "base v0.2.0" > "$GREMIO_DIR/data/gremio.db"; echo "wal v0.2.0" > "$GREMIO_DIR/data/gremio.db-wal"
      exit 22
    fi
    exit 0 ;;
  */gremio.version) cat "$FIXTURES/gremio.version" ;;
  */releases/latest) printf '{"tag_name": "%s"}' "$(cat "$FIXTURES/latest")" ;;
  */releases/download/*) cp "$FIXTURES/$(basename "$url")" "$out" ;;
  *) exit 22 ;;
esac
STUB
# shellcheck disable=SC2016 # el stub debe escribir $* literal
printf '#!/bin/bash\necho "$*" >> "$FIXTURES/systemctl.log"\n' > "$work/bin/systemctl"
# install falla al reemplazar el binario si FAIL_INSTALL está definida (disco lleno, para el trap ERR).
cat > "$work/bin/install" <<'STUB'
#!/bin/bash
[ -n "${FAIL_INSTALL:-}" ] && [ "${!#}" = "$GREMIO_DIR/gremio" ] && exit 1
exec /usr/bin/install "$@"
STUB
chmod +x "$work/bin/curl" "$work/bin/systemctl" "$work/bin/install"
export PATH="$work/bin:$PATH"

arch=$(uname -m); case "$arch" in aarch64) arch=arm64 ;; x86_64) arch=amd64 ;; esac
release() { # release <tag> <contenido del binario>
  local tag=$1 dir="$work/build-$1"
  mkdir -p "$dir"
  printf '%s\n' "$2" > "$dir/gremio"
  tar -czf "$FIXTURES/gremio_${tag#v}_linux_${arch}.tar.gz" -C "$dir" gremio
  (cd "$FIXTURES" && sha256sum gremio_*.tar.gz > checksums.txt)
}

# 1. Instalación inicial desde la última release.
release v0.1.0 "binario v0.1.0"
echo v0.1.0 > "$FIXTURES/latest"
echo "base v0.1.0" > "$GREMIO_DIR/data/gremio.db"
"$updater" || fail "la instalación inicial falló"
grep -q "binario v0.1.0" "$GREMIO_DIR/gremio" || fail "no instaló v0.1.0"
[ "$(cat "$GREMIO_DIR/.release")" = v0.1.0 ] || fail ".release no quedó en v0.1.0"
# El -wal trae transacciones sin volcar: v0.1.0 murió por SIGKILL u OOM.
echo "wal v0.1.0" > "$GREMIO_DIR/data/gremio.db-wal"
echo "shm v0.1.0" > "$GREMIO_DIR/data/gremio.db-shm"

# 2. Misma versión: no toca nada.
: > "$FIXTURES/systemctl.log"
"$updater" || fail "la segunda corrida falló"
[ ! -s "$FIXTURES/systemctl.log" ] || fail "reinició el servicio sin versión nueva"

# 3. Versión fijada (GitOps) que no queda lista: rollback del binario y de la base.
release v0.2.0 "binario broken v0.2.0"
echo v0.2.0 > "$FIXTURES/gremio.version"
export GREMIO_VERSION_URL=https://example.org/gremio.version
if "$updater"; then fail "una versión que no queda lista debería devolver error"; fi
grep -q "binario v0.1.0" "$GREMIO_DIR/gremio" || fail "el rollback no restauró el binario"
grep -q "base v0.1.0" "$GREMIO_DIR/data/gremio.db" || fail "el rollback no restauró la base"
grep -q "wal v0.1.0" "$GREMIO_DIR/data/gremio.db-wal" || fail "el rollback no restauró el gremio.db-wal anterior"
[ ! -e "$GREMIO_DIR/data/gremio.db-shm" ] || fail "el rollback dejó el gremio.db-shm"
[ "$(stat -c '%U %a' "$GREMIO_DIR/data/gremio.db")" = "gremio 600" ] || fail "gremio.db restaurado sin dueño gremio y 600"
[ "$(stat -c '%U %a' "$GREMIO_DIR/data/gremio.db-wal")" = "gremio 600" ] || fail "gremio.db-wal restaurado sin dueño gremio y 600"
[ "$(cat "$GREMIO_DIR/.release")" = v0.1.0 ] || fail ".release cambió tras el rollback"
[ "$(cat "$GREMIO_DIR/.failed")" = v0.2.0 ] || fail "no registró v0.2.0 como fallida"

# 3b. La versión que ya falló no se reintenta en cada pasada del timer.
: > "$FIXTURES/systemctl.log"
"$updater" 2>/dev/null || fail "reintentar una versión fallida debería salir sin error"
[ ! -s "$FIXTURES/systemctl.log" ] || fail "reintentó la versión que ya había fallado"

# 3c. Un archivo sin binario se rechaza sin detener el servicio.
mkdir -p "$work/build-v0.3.0" && echo x > "$work/build-v0.3.0/LEEME"
tar -czf "$FIXTURES/gremio_0.3.0_linux_${arch}.tar.gz" -C "$work/build-v0.3.0" LEEME
(cd "$FIXTURES" && sha256sum gremio_*.tar.gz > checksums.txt)
echo v0.3.0 > "$FIXTURES/gremio.version"
if "$updater" 2>/dev/null; then fail "aceptó un archivo sin binario"; fi
[ ! -s "$FIXTURES/systemctl.log" ] || fail "detuvo el servicio con un archivo sin binario"

# 3d. Una versión nueva que sí queda lista se instala y limpia la marca de fallida.
release v0.4.0 "binario v0.4.0"
echo v0.4.0 > "$FIXTURES/gremio.version"
"$updater" || fail "no instaló v0.4.0"
grep -q "binario v0.4.0" "$GREMIO_DIR/gremio" || fail "no instaló v0.4.0"
[ "$(cat "$GREMIO_DIR/.release")" = v0.4.0 ] || fail ".release no quedó en v0.4.0"
[ ! -e "$GREMIO_DIR/.failed" ] || fail "no borró .failed tras una actualización buena"

# 3e. Si algo falla con el servicio detenido, el trap lo vuelve a arrancar.
release v0.5.0 "binario v0.5.0"
echo v0.5.0 > "$FIXTURES/gremio.version"
: > "$FIXTURES/systemctl.log"
if FAIL_INSTALL=1 "$updater" 2>/dev/null; then fail "debería fallar si install falla"; fi
[ "$(tail -n1 "$FIXTURES/systemctl.log")" = "start gremio" ] || fail "dejó el servicio detenido tras un error"
grep -q "binario v0.4.0" "$GREMIO_DIR/gremio" || fail "cambió el binario pese al error"

# 4. Un tag inválido se rechaza antes de descargar nada.
echo 'v1.0.0;rm -rf /' > "$FIXTURES/gremio.version"
if "$updater" 2>/dev/null; then fail "aceptó un tag inválido"; fi

echo "gremio-update: ok"
