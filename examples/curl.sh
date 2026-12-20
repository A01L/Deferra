#!/usr/bin/env bash
# Deferra API examples. Token: sudo deferra token
API=http://127.0.0.1:7979
TOKEN=${DEFERRA_TOKEN:?set DEFERRA_TOKEN}
H=(-H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json")

# one-off job at an exact time
curl -s "$API/v1/jobs" "${H[@]}" -d '{
  "url": "https://example.com/hooks/remind",
  "method": "POST",
  "run_at": "2026-12-21T10:00:00+05:00",
  "payload": {"user_id": 15, "text": "Встреча через час"}
}'

# after a delay, with an idempotency key (a repeated call returns the same job)
curl -s "$API/v1/jobs" "${H[@]}" -d '{"url":"https://example.com/orders/42/expire","delay":"30m","key":"order-42-expire","payload":{"order":42}}'

# GET: payload goes into the query string -> https://example.com/ping?site=jcs
curl -s "$API/v1/jobs" "${H[@]}" -d '{"url":"https://example.com/ping","method":"GET","delay":"10s","payload":{"site":"jcs"}}'

# recurring: every weekday at 09:00 Almaty time
curl -s "$API/v1/jobs" "${H[@]}" -d '{"url":"https://example.com/report","cron":"0 9 * * MON-FRI","timezone":"Asia/Almaty"}'

# list, status, edit, cancel
curl -s "$API/v1/jobs?status=pending&limit=20" "${H[@]}"
# curl -s "$API/v1/jobs/dfr_..." "${H[@]}"
# curl -s -X PATCH "$API/v1/jobs/dfr_..." "${H[@]}" -d '{"run_at":"2026-12-25 12:00"}'
# curl -s -X DELETE "$API/v1/jobs/dfr_..." "${H[@]}"
