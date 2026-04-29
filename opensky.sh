#!/bin/bash

set -a
source <(grep -E '^[A-Z_]+=.' .env)
set +a

# Timestamps pentru ultimele 2 ore
BEGIN=$(date -v-2H +%s 2>/dev/null || date -d '2 hours ago' +%s)
END=$(date +%s)

echo "Interval: $BEGIN -> $END"

docker run --rm \
  -e CLIENT_ID="$OPENSKY_CLIENT_ID" \
  -e CLIENT_SECRET="$OPENSKY_CLIENT_SECRET" \
  -e BEGIN="$BEGIN" \
  -e END="$END" \
  alpine/curl \
  sh -c '
    TOKEN=$(curl -s -X POST \
      "https://auth.opensky-network.org/auth/realms/opensky-network/protocol/openid-connect/token" \
      -H "Content-Type: application/x-www-form-urlencoded" \
      -d "grant_type=client_credentials" \
      -d "client_id=${CLIENT_ID}" \
      -d "client_secret=${CLIENT_SECRET}" \
      | grep -o "\"access_token\":\"[^\"]*" | cut -d"\"" -f4)

    echo "Token OK, fac request pentru EDDF begin=$BEGIN end=$END"

    curl -v \
      -H "Authorization: Bearer $TOKEN" \
      "https://opensky-network.org/api/flights/arrival?airport=EDDF&begin=${BEGIN}&end=${END}"
  '