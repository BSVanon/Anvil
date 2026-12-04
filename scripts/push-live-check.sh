#!/usr/bin/env bash
# Release-gate live check for web push. Operator-run, never part of the tests.
#
# It needs real push services, so it cannot run in CI:
#   - a Chrome profile (FCM) and a Firefox profile (autopush), each with a
#     page that calls pushManager.subscribe and POSTs the subscription to
#     /registerDevice over BRC-31 for an owner whose messagebox you control;
#   - two nodes you run locally (NODE_A, NODE_B), both with push.enabled.
#
# Usage: NODE_A=http://127.0.0.1:8080 NODE_B=http://127.0.0.1:8081 \
#        scripts/push-live-check.sh
#
# Step 1 is automatic: both nodes advertise web_push and a VAPID public key.
# Steps 2 to 5 print what to do and what you must see; answer y or n.
set -u

NODE_A="${NODE_A:-http://127.0.0.1:8080}"
NODE_B="${NODE_B:-http://127.0.0.1:8081}"
fail=0

check_node() {
  local name="$1" base="$2" body
  body="$(curl -fsS "$base/.well-known/anvil")" || { echo "FAIL $name: manifest unreachable"; return 1; }
  if ! printf '%s' "$body" | grep -q '"web_push"'; then
    echo "FAIL $name: manifest lists no web_push service"; return 1
  fi
  if ! printf '%s' "$body" | grep -q 'vapid_public_key'; then
    echo "FAIL $name: manifest shows no vapid_public_key"; return 1
  fi
  echo "ok   $name advertises web_push with a VAPID public key"
}

ask() {
  local prompt="$1" answer
  read -r -p "$prompt [y/n] " answer
  if [ "$answer" != "y" ]; then
    echo "FAIL: $prompt"
    fail=1
  else
    echo "ok   $prompt"
  fi
}

check_node "node A" "$NODE_A" || fail=1
check_node "node B" "$NODE_B" || fail=1

echo
echo "Step 2: register the Chrome subscription (FCM endpoint) and the Firefox"
echo "subscription (autopush endpoint) on node A, scope messageBox=inbox, with an"
echo "owner VAPID pair for Chrome and none for Firefox."
ask "Both registrations answered status success"

echo
echo "Step 3: deliver one message to that inbox, then five more within the window."
echo "A device gets at most one push in any window: one wake-up at once, and one"
echo "more at the end of the window (push.coalesce_seconds) for the burst, then none."
ask "Each browser showed one wake-up at once and one more at the window's end, none after, with no message content"
ask "Chrome's push was signed with your own VAPID key (FCM accepted it, no 403)"
ask "Firefox's push was accepted with the node key (no 403)"

echo
echo "Step 4: register the same subscriptions on node B and send to its inbox."
ask "Both nodes can wake the same device with the owner key (Chrome)"

echo
echo "Step 5: unsubscribe in the browser, send again, wait one window."
ask "GET /devices no longer lists the device after the push service answered 404 or 410"

echo
if [ "$fail" -ne 0 ]; then
  echo "RESULT: FAIL, do not release"
  exit 1
fi
echo "RESULT: PASS"
