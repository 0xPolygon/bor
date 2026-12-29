#!/bin/bash
# Self-generated SLH-DSA-SHA2-128s vectors (pure, empty context). Half are signed
# by circl and half by OpenSSL; both libraries then verify every one of them.
# Any failure stops the script with a non-zero exit code.
set -euo pipefail
# OPENSSL_DIR is the install prefix of an OpenSSL >= 3.5. Empty uses the system one.
O=${OPENSSL_DIR:+$OPENSSL_DIR/bin/}openssl
D=${1:?usage: slh_selfgen.sh <new-output-dir>}
HERE=$(cd "$(dirname "$0")" && pwd)
mkdir "$D" # fails if it exists, so old vectors never mix with new ones
D=$(cd "$D" && pwd) # absolute: the script changes directory below
cd "$HERE/slhgen"
go run . sign "$D"
ossl_sign() { # len idx
  set -euo pipefail
  b=$(printf "%s/o_%05d_%d" "$D" "$1" "$2")
  "$O" genpkey -algorithm SLH-DSA-SHA2-128s -out "$b.key"
  "$O" pkey -in "$b.key" -pubout -outform DER -out "$b.der"
  tail -c 32 "$b.der" > "$b.pk"
  head -c "$1" /dev/urandom > "$b.msg"
  "$O" pkeyutl -sign -inkey "$b.key" -rawin -in "$b.msg" -out "$b.sig"
  rm -f "$b.key" "$b.der"
}
export -f ossl_sign; export O D
# The openssl command line tool cannot read a 0-byte message, so OpenSSL signs
# from 1 byte up. osslverify checks the 0-byte messages signed by circl.
{ for i in 0 1 2 3 4 5 6 7; do for l in 1 32 33 1024; do echo "$l $i"; done; done; echo "65536 0"; echo "65536 1"; } | xargs -P 12 -n 2 bash -c 'ossl_sign "$0" "$1"'
BIN=$(mktemp -d)
trap 'rm -f "$BIN/osslverify"; rmdir "$BIN"' EXIT
"${CC:-cc}" -Wall -Wextra -Werror ${OPENSSL_DIR:+"-I$OPENSSL_DIR/include" "-L$OPENSSL_DIR/lib"} \
  -o "$BIN/osslverify" "$HERE/osslverify.c" -lcrypto
BASES=()
for p in "$D"/*.pk; do BASES+=("${p%.pk}"); done
"$BIN/osslverify" "${BASES[@]}"
go run . verify "$D"
