#!/bin/sh
set -eu

: "${AIOPS_URL:=http://127.0.0.1:8080}"
: "${AIOPS_WEBHOOK_TOKEN:?set webhook token}"
: "${AIOPS_OPERATOR_TOKEN:?set operator token}"
: "${AIOPS_SERVICE:?set a configured staging service}"
: "${AIOPS_SMOKE_WAIT:=150}"

curl -fsS --max-time 10 "$AIOPS_URL/readyz" >/dev/null
stamp=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
event=$(jq -nc --arg at "$stamp" --arg service "$AIOPS_SERVICE" \
  '{version:"4",status:"firing",alerts:[{status:"firing",startsAt:$at,labels:{service:$service,alertname:"VoyantiaStagingSmoke",severity:"test"}}]}')
id=$(curl -fsS --max-time 10 -X POST "$AIOPS_URL/v1/alertmanager" \
  -H "Authorization: Bearer $AIOPS_WEBHOOK_TOKEN" -H 'Content-Type: application/json' \
  --data "$event" | jq -er '.ids[0]')

elapsed=0
while [ "$elapsed" -lt "$AIOPS_SMOKE_WAIT" ]; do
  record=$(curl -fsS --max-time 10 "$AIOPS_URL/v1/incidents/$id" -H "Authorization: Bearer $AIOPS_OPERATOR_TOKEN")
  case "$(printf '%s' "$record" | jq -er '.state')" in
    completed)
      printf '%s\n' "$record" | jq -e '
        select((.report.facts | length) > 0 and
        ([.evidence.readings[] | select(.status == "available")] | length) > 0)'
      exit 0
      ;;
    failed)
      printf '%s\n' "$record" >&2
      exit 1
      ;;
  esac
  sleep 3
  elapsed=$((elapsed + 3))
done
printf 'incident %s did not complete within %s seconds\n' "$id" "$AIOPS_SMOKE_WAIT" >&2
exit 1
