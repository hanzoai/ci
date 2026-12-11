#!/usr/bin/env bash
# Tests for bin/site. Runs OFFLINE two ways: SITE_PLAN=1 stops the
# script before the first network call and prints the manifest it would upload,
# and a `curl` shim on PATH records every request and answers it from a fixture.
# So every case here is deterministic and needs no token, no bucket and no
# cluster. Run: bash bin/site_test.sh
#
# THE ADDRESSES ARE THE POINT of the shim half. They were described in a comment
# and asserted nowhere, and when cloud split the deploy route in two — /deploy
# became the archive upload alone, reading any body as BYTES — this script went
# on sending its JSON enqueue there. Every static site in the estate stopped
# publishing at once, each build green to the last step, and the whole suite
# stayed PASS throughout. A wire nobody asserts is a wire that moves.
set -uo pipefail
cd "$(dirname "$0")/.."
SD="$PWD/bin/site"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0

plan() { SITE_PLAN=1 bash "$SD" a-slug "$1" 2>&1; }
t() { # t <name> <got> <want>
  if [ "$2" = "$3" ]; then printf 'ok    %-56s -> %s\n' "$1" "$2"
  else printf 'FAIL  %-56s -> %s (want %s)\n' "$1" "$2" "$3"; fail=1; fi
}
# field <dir> <key> <col>  — the ctype (2) or cachectl (3) column for one key
field() { plan "$1" | awk -F'\t' -v k="$2" -v c="$3" '$1==k{print $c}'; }

site="$tmp/site"; mkdir -p "$site/assets" "$site/nested/deep"
echo '<h1>hi</h1>'  > "$site/index.html"
echo 'body{}'       > "$site/assets/app.4f3a9c21.css"
echo 'x'            > "$site/assets/plain.css"
echo 'y'            > "$site/assets/chunk-AB12CD34.js"
echo '{}'           > "$site/data.json"
echo 'z'            > "$site/nested/deep/page.html"
echo 'hanzo.ai'     > "$site/CNAME"

# --- the manifest ------------------------------------------------------------
# Keys are RELATIVE to the export root: cloud reconciles keep[rel] against them,
# so a leading ./ or an absolute path would match nothing and the completion
# would prune the entire live site.
t "keys are relative, no leading ./"  "$(plan "$site" | awk -F'\t' 'NR>1&&$1~/^\.?\//{print "ABS"}' | head -1)" ""
t "nested paths keep their subdirs"   "$(plan "$site" | awk -F'\t' '$1=="nested/deep/page.html"{print "yes"}')" "yes"
# CNAME is a GitHub Pages artifact: it means nothing to S3 and would ship a stale
# hostname claim into the bucket.
t "CNAME does not travel"             "$(plan "$site" | awk -F'\t' '$1=="CNAME"{print "leaked"}')" ""
t "file count excludes CNAME"         "$(plan "$site" | head -1 | grep -o 'files=[0-9]*')" "files=7"

# --- content type ------------------------------------------------------------
# What the object stores, and the fallback the serving path uses for a key whose
# extension it does not recognise. An object stored as application/octet-stream
# is one a browser DOWNLOADS instead of rendering.
t "html"  "$(field "$site" index.html 2)"              "text/html; charset=utf-8"
t "css"   "$(field "$site" assets/plain.css 2)"        "text/css; charset=utf-8"
t "js"    "$(field "$site" assets/chunk-AB12CD34.js 2)" "text/javascript; charset=utf-8"
t "json"  "$(field "$site" data.json 2)"               "application/json; charset=utf-8"

# --- fail closed -------------------------------------------------------------
# reconcilePrefix deletes whatever the manifest omits, so an empty manifest is a
# request to delete the live site. A build that enumerated nothing has failed.
empty="$tmp/empty"; mkdir -p "$empty"
plan "$empty" >/dev/null 2>&1
t "empty export is refused"  "$?"  "1"
only_cname="$tmp/onlycname"; mkdir -p "$only_cname"; echo x > "$only_cname/CNAME"
plan "$only_cname" >/dev/null 2>&1
t "a dir holding only CNAME is empty too"  "$?"  "1"
plan "$tmp/does-not-exist" >/dev/null 2>&1
t "missing export dir is refused"  "$?"  "1"

# --- the credential ----------------------------------------------------------
# Not in PLAN mode (that is the offline seam), but a real run must refuse to
# start rather than enqueue a deployment it cannot complete.
out=$(HANZO_DEPLOY_TOKEN= bash "$SD" a-slug "$site" 2>&1); rc=$?
t "no token: exits non-zero"          "$rc"  "1"
t "no token: says which secret"       "$(printf '%s' "$out" | grep -c HANZO_DEPLOY_TOKEN)"  "1"

# The credential preflight fails OPEN, and this is the case that proves it.
# curl writes 000 to stdout itself when it cannot connect, so an added
# `|| echo 000` made the code `000000` — matching no case, taking the
# hard-fail branch, and reporting an unreachable API as a revoked token.
# Every deploy in the estate would refuse to start during a blip, blaming a
# credential that was fine. Port 1 on loopback is refused without leaving
# the machine, so this stays offline like the rest of the suite.
out=$(NO_PROXY=127.0.0.1 no_proxy=127.0.0.1 HANZO_API=http://127.0.0.1:1 HANZO_DEPLOY_TOKEN=sk-unused bash "$SD" a-slug "$site" 2>&1)
t "unreachable API: warns rather than blaming the token"  "$(printf '%s' "$out" | grep -c 'could not reach')"     "1"
t "unreachable API: claims no revocation"                 "$(printf '%s' "$out" | grep -c 'does not authenticate')" "0"

# A REACHABLE API that refuses the preflight must not stop the deploy either,
# and that is the case that actually froze the Sites plane: /v1/keys is the
# session-scoped key-MANAGEMENT route, so it answers a machine `sk-` key and an
# anonymous caller identically (403 "sign in to manage API keys" — measured
# against the live API). The old preflight read any non-200 as proof of
# revocation and exited, so hanzo.ai and hips died there in ~1s on every run
# with the whole build and every gate green above them.
#
# A local server that answers 403 to everything stands in for that shape, so the
# suite stays offline. Python is already required by nothing else here, so this
# uses a bash TCP responder: one connection, one canned response, then gone.
resp="$tmp/403.sh"
cat > "$resp" <<'EOS'
while :; do
  printf 'HTTP/1.1 403 Forbidden
Content-Length: 2
Connection: close

{}' | nc -l 127.0.0.1 8731 >/dev/null 2>&1 || break
done
EOS
if command -v nc >/dev/null 2>&1; then
  bash "$resp" & responder=$!
  sleep 0.4
  out=$(NO_PROXY=127.0.0.1 no_proxy=127.0.0.1 HANZO_API=http://127.0.0.1:8731 HANZO_DEPLOY_TOKEN=sk-unused bash "$SD" a-slug "$site" 2>&1)
  kill "$responder" 2>/dev/null; wait "$responder" 2>/dev/null
  t "reachable 403: does not claim revocation"  "$(printf '%s' "$out" | grep -c 'does not authenticate')"  "0"
  t "reachable 403: gets past the preflight"    "$(printf '%s' "$out" | grep -c 'did not read as a live key')"  "1"
fi

# --- the wire ----------------------------------------------------------------
# A curl shim that RECORDS every request and answers it from a fixture, so the
# three addresses, the two bodies and the fields on a per-object POST are all
# asserted rather than described. The shim refuses an address it does not know,
# which is what turns a moved route into a red test instead of a live outage.
shim="$tmp/bin"; mkdir -p "$shim"
cat > "$shim/curl" <<'SHIM'
#!/usr/bin/env bash
out=/dev/null hdr=/dev/null url= method=GET body= src= wfmt= fields=()
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -D) hdr="$2"; shift 2 ;;
    -X) method="$2"; shift 2 ;;
    -d) body="$2"; shift 2 ;;
    # The FILE, not its contents. `$(cat f)` strips trailing newlines, and the
    # completion body is the one request whose exact byte COUNT is asserted —
    # recording it through a command substitution made the record a byte shorter
    # than the thing sent, which is precisely the error a size test cannot carry.
    --data-binary) src="${2#@}"; shift 2 ;;
    -F) fields+=("$2"); shift 2 ;;
    -w) wfmt="$2"; shift 2 ;;
    # A batch: one section per object, answered on stdout the way `write-out`
    # would, so bin/site reads its own results out of what the shim prints.
    -K) cfg="$2"; shift 2 ;;
    http*) url="$1"; shift ;;
    *) shift ;;
  esac
done
if [ -n "${cfg:-}" ]; then
  awk -v dir="$T_DIR" '
    function flush(   ok) {
      if (url != "") {
        ok = (url ~ /^https:\/\/s3\.test\//)
        if (ok) print fields >> (dir "/uploads")
        printf "%s %s\n", (ok ? "204" : "000"), rel
      }
      url = ""; fields = ""; rel = ""
    }
    /^url = /   { flush(); u = $0; sub(/^url = "/, "", u); sub(/"$/, "", u); url = u; next }
    /^form = /  { f = $0; sub(/^form = "/, "", f); sub(/"$/, "", f); fields = (fields == "" ? f : fields "|" f); next }
    /^write-out = / { w = $0; sub(/^write-out = "%\{http_code\} /, "", w); sub(/\\n"$/, "", w); rel = w; next }
    END { flush() }' "$cfg"
  exit 0
fi
printf '%s %s\n' "$method" "$url" >> "$T_DIR/calls"
case "$url" in
  # /complete before /deployments: the completion address ends in the collection
  # it belongs to, so the looser pattern would swallow it.
  */complete)      if [ -n "$src" ]; then cp "$src" "$T_DIR/complete.body"
                   else printf '%s' "$body" > "$T_DIR/complete.body"; fi
                   # T_409 counts how many completions the plane refuses as
                   # incomplete before it takes one.
                   c=$(cat "$T_DIR/c409" 2>/dev/null || echo 0); c=$((c + 1)); echo "$c" > "$T_DIR/c409"
                   if [ "$c" -le "${T_409:-0}" ]; then
                     printf '{"code":"conflict","detail":"1 of 3 keys of the release are not in the store: about.html"}' > "$out"; printf '409'
                   else printf '%s' "$T_DONE" > "$out"; printf '200'; fi ;;
  # The store's own listing of the prefix (bin/site step 1b). T_HELD is its body,
  # and T_HELD2 the body of every later listing; unset answers 404, which is a
  # plane that does not list.
  # What was uploaded since is in the store too, with its bytes' MD5, unless
  # T_LOSE names it: a key the store drops however often it is sent.
  */deployments/dep_x/objects)
                   l=$(cat "$T_DIR/lists" 2>/dev/null || echo 0); l=$((l + 1)); echo "$l" > "$T_DIR/lists"
                   h=${T_HELD:-}; [ "$l" -gt 1 ] && [ -n "${T_HELD2:-}" ] && h=$T_HELD2
                   if [ -z "$h" ]; then printf '{}' > "$out"; printf '404'; exit 0; fi
                   sent=$(awk -F'|' '{k=""; f=""; for (i = 1; i <= NF; i++) { if ($i ~ /^key=/) k = substr($i, 5); if ($i ~ /^file=@/) f = substr($i, 7) }
                                      sub(/^[^\/]+\/[^\/]+\//, "", k); if (k != "" && k != ENVIRON["T_LOSE"]) print k "\t" f }' "$T_DIR/uploads" 2>/dev/null \
                          | while IFS=$'\t' read -r k f; do
                              m=$( (md5sum < "$f" 2>/dev/null || md5 -q "$f") | cut -c1-32)
                              jq -nc --arg k "$k" --arg m "$m" '{key:$k, size:0, etag:$m}'
                            done | jq -sc .)
                   jq -c --argjson s "${sent:-[]}" --arg lose "${T_LOSE:-}" \
                     '.objects = ([.objects[] | select(.key != $lose) | select(.key as $k | ($s | map(.key) | index($k)) | not)] + $s)' <<<"$h" > "$out"
                   printf '200' ;;
  */deployments)   printf '%s' "$body" > "$T_DIR/enqueue.body";  printf '%s' "$T_ENQ"  > "$out"; printf '202' ;;
  */v1/keys)       printf '200' ;;
  # Counted, and 503 for the first T_5XX calls, so a retry can be OBSERVED
  # rather than inferred. T_5XX is unset for every case above, which leaves this
  # a plain 200.
  */v1/projects)   n=$(cat "$T_DIR/n" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$T_DIR/n"
                   printf '%s' "${T_HELDBY:-"{}"}" > "$out"
                   if [ "$n" -le "${T_5XX:-0}" ]; then printf '503'; else printf '%s' "${T_CREATE:-200}"; fi ;;
  # The deployment the run completed, as cloud records it: what the completion
  # sent, which is what cloud stores (apps/projects/deploy.go land). T_REC
  # replaces it to make the record disagree.
  */v1/projects/a-slug/deployments/dep_x)
                   if [ -n "${T_REC:-}" ]; then printf '%s' "$T_REC"
                   else jq -c '{id:"dep_x", status, files, bytes}' "$T_DIR/complete.body"; fi ;;
  # The project. T_CURRENT names the deployment it serves.
  # T_OWN answers whether this key reaches the project (404 when absent or held
  # by another org). T_OWN_FIRST overrides only the first GET (e.g. 404 -> race
  # on create -> 200 on re-check).
  */v1/projects/a-slug) if [ -n "$wfmt" ]; then
                     g=$(cat "$T_DIR/g" 2>/dev/null || echo 0); g=$((g + 1)); echo "$g" > "$T_DIR/g"
                     if [ "$g" = 1 ] && [ -n "${T_OWN_FIRST:-}" ]; then printf '%s' "$T_OWN_FIRST"
                     else printf '%s' "${T_OWN:-200}"; fi
                   else printf '{"liveUrl":"https://a-slug.hanzo.app","status":"live","currentDeploymentId":"%s"}' "${T_CURRENT:-dep_x}"; fi ;;
  https://s3.test/*) printf '%s\n' "$(IFS='|'; printf '%s' "${fields[*]}")" >> "$T_DIR/uploads" ;;
  # The published page, read back. bin/site downloads the live URL and compares
  # what arrived against the promised content-length, so an answer here is a body
  # AND a header that agrees with it. T_BACK picks what the edge returns, which is
  # what makes the verifier's own failure paths reachable.
  https://a-slug.hanzo.app*)
                   case "${T_BACK:-ok}" in
                     empty) : > "$out";           len=0  ;;
                     short) printf 'hi' > "$out"; len=99 ;;
                     # A client preview before sign-off: the edge answers its
                     # host 404 for everyone.
                     unpublished) printf 'Not Found' > "$out"
                            printf 'content-length: 9\r\n' > "$hdr"
                            printf '404'; exit 0 ;;
                     # A host that answers with a sign-in instead of its page.
                     signin) : > "$out"
                            printf 'content-length: 0\r\n' > "$hdr"
                            printf '401'; exit 0 ;;
                     # The plane failing, not withholding.
                     unavailable) : > "$out"
                            printf 'content-length: 0\r\n' > "$hdr"
                            printf '503'; exit 0 ;;
                     # A redirect hop then a chunked 200: -L keeps both
                     # header blocks, and only the second one is the answer.
                     redirected) printf '<h1>hi</h1>\n' > "$out"
                            printf 'HTTP/2 301\r\ncontent-length: 17\r\nlocation: /\r\n\r\nHTTP/2 200\r\n\r\n' > "$hdr"
                            printf '200'; exit 0 ;;
                     *)     printf '<h1>hi</h1>\n' > "$out"
                            len=$(wc -c < "$out" | tr -d ' ') ;;
                   esac
                   printf 'content-length: %s\r\n' "$len" > "$hdr"
                   printf '200' ;;
  *) echo "shim: unexpected url $url" >&2; exit 9 ;;
esac
SHIM
chmod +x "$shim/curl"

# The clock, faked for the same reason the wire is. Every sleep reachable from
# here is a propagation or backoff delay whose LENGTH nothing asserts — the
# retry cases count calls, not seconds — so the real ones spent the better part
# of a minute per run proving something no case reads.
printf '#!/usr/bin/env bash\nexit 0\n' > "$shim/sleep"; chmod +x "$shim/sleep"

ENQ='{"id":"dep_x","version":7,"status":"queued","bucket":"hanzo-sites","prefix":"acme/a-slug",
      "upload":{"url":"https://s3.test/hanzo-sites","prefix":"acme/a-slug",
                "fields":{"key":"acme/a-slug/","policy":"POLICY","x-amz-signature":"SIG"}}}'
DONE='{"status":"live","liveUrl":"https://a-slug.hanzo.app","version":7,"files":6,"bytes":42}'
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 SITE_REPO= \
      T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" bash "$SD" a-slug "$site" 2>&1); rc=$?
calls="$tmp/calls"
t "a full deploy succeeds"  "$rc"  "0"

# THE regression: the enqueue opens a deployment where deployments are created.
t "enqueue POSTs the deployments collection" \
  "$(grep -c '^POST https://api.test/v1/projects/a-slug/deployments$' "$calls")"  "1"
t "nothing JSON is sent to the archive address" \
  "$(grep -c '/v1/projects/a-slug/deploy$' "$calls")"  "0"
t "the completion names the deployment" \
  "$(grep -c '^POST https://api.test/v1/projects/a-slug/deployments/dep_x/complete$' "$calls")"  "1"

# `commit` is the whole enqueue body. `source` was the Content-Type discriminator
# the split removed and `branch` is discarded server-side; a field the server
# does not read is one this script must not claim to send.
t "the enqueue body is commit and nothing else" \
  "$(jq -r 'keys|join(",")' "$tmp/enqueue.body")"  "commit"
t "the commit travels"  "$(jq -r .commit "$tmp/enqueue.body")"  "abc123"

# The completion carries the manifest cloud prunes against, so a short one
# deletes live pages. It is the six files plus the release's own hash record.
t "the completion reports live"        "$(jq -r .status "$tmp/complete.body")"        "live"
t "the completion carries every key"   "$(jq -r '.keys|length' "$tmp/complete.body")" "7"
t "the manifest is relative"           "$(jq -r '.keys|index("nested/deep/page.html")|type' "$tmp/complete.body")" "number"
t "the completion counts the files"    "$(jq -r .files "$tmp/complete.body")"         "7"

# One object POST per file, each carrying the grant verbatim EXCEPT `key`: the
# grant's key is the starts-with placeholder, and forwarding it alongside the
# real one posts `key` twice, which S3 answers 400 for every object — the whole
# of the first end-to-end run, 8403 files and 8403 400s.
t "one upload per file"  "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "7"
t "the real key is sent, once" \
  "$(grep -c 'key=acme/a-slug/index\.html' "$tmp/uploads")"  "1"
t "the placeholder key is dropped" \
  "$(grep -c 'key=acme/a-slug/|' "$tmp/uploads")"  "0"
t "the signed fields travel untouched" \
  "$(grep -c 'policy=POLICY' "$tmp/uploads")"  "7"
# S3 ignores every field after the file part, so a grant field trailing the body
# is silently dropped and the signature check fails.
t "file goes last"  "$(grep -c 'file=@[^|]*$' "$tmp/uploads")"  "7"
# The cache policy is the server's: it composes CacheControlFor on every request
# and does not read the stored header, so a copy of that rule sent from here
# reaches no reader and is free to drift.
t "no cache policy is stamped from here"  "$(grep -c 'Cache-Control=' "$tmp/uploads")"  "0"

# --- the edge body limit ------------------------------------------------------
# The completion manifest is the ONE body this lane still posts through
# api.hanzo.ai, and it grows with the object count. Cloud caps nothing on that
# route — apps/projects/deploy.go:388 declares `Keys []string` with no length
# check — so the only bound is the edge's 16 MiB BodyLimit, and past it fasthttp
# refuses the POST before any handler runs and answers only "Error when parsing
# request", which names neither size nor cause.
#
# Reaching that as a 400 would be the expensive way to learn it: it is the LAST
# of the three calls, so every object is already in the bucket and the deployment
# is already open. Hence measured before the enqueue, and what these cases pin is
# not only that it fires but that it fires having sent nothing.
t "the release size is reported, with the limit" \
  "$(printf '%s' "$out" | grep -cF 'of the 16.0 MiB edge limit')"  "1"

# The REAL body the happy path just sent, so the boundary below is measured
# against the thing itself rather than against an estimate of it.
exact=$(wc -c < "$tmp/complete.body" | tr -d ' ')

rm -f "$tmp/calls" "$tmp/complete.body"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      GATEWAY_BODY_LIMIT=1 bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a manifest past the edge limit refuses"   "$rc"  "1"
t "  ...naming the server's own knob"        "$(printf '%s' "$out" | grep -c GATEWAY_BODY_LIMIT)"           "1"
t "  ...and where that knob is defined"      "$(printf '%s' "$out" | grep -cF 'internal/edge/edge.go')"      "1"
t "  ...and the opaque answer it replaces"   "$(printf '%s' "$out" | grep -c 'Error when parsing request')" "1"
t "  ...and what to do about it"             "$(printf '%s' "$out" | grep -c 'Reduce the object count')"    "1"
# The whole reason it is measured first. A check that fires after the bytes have
# moved is a slower route to the same outage, and it leaves a deployment open.
t "  ...having sent nothing at all"          "$(cat "$tmp/calls" 2>/dev/null | wc -l | tr -d ' ')"  "0"

# THE OTHER SIDE OF THE BOUNDARY, and the half that matters more: this check is
# only ever allowed to turn a failure into a readable one. A publish that would
# have worked must still work, or the fleet learns to route around the gate.
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      GATEWAY_BODY_LIMIT="$exact" bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a manifest exactly AT the limit publishes"  "$rc"  "0"
# The size the release line reports must not depend on the runner's locale: awk
# renders "16,0 MiB" under a comma-decimal one, and that number is both read by
# people and matched by this suite. Skipped where the locale is not installed —
# a bare runner ships C only — so it fires on a dev machine and never lies.
#
# `grep -cF`, and that is the whole assertion: as a REGEX, `16.0` matches `16,0`,
# so the un-anchored form passes under exactly the locale it exists to catch.
# Not `grep -q`: it exits on the first match, SIGPIPEs `locale`, and this suite
# runs under `set -o pipefail` — so the pipeline reports 141 and the condition is
# FALSE no matter what is installed. The block simply never ran.
if locale -a 2>/dev/null | grep -ix 'de_DE.UTF-8' >/dev/null; then
  o=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      LC_ALL=de_DE.UTF-8 bash "$SD" a-slug "$site" 2>&1)
  t "the size reads the same under a comma locale" "$(printf '%s' "$o" | grep -cF '16.0 MiB edge limit')" "1"
fi
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      GATEWAY_BODY_LIMIT="$((exact - 1))" bash "$SD" a-slug "$site" 2>&1); rc=$?
t "one byte past the limit refuses"            "$rc"  "1"
# Readable in the band where a site FIRST crosses, which is the ~100 KiB just
# above the cap: there both sides round to "16.0 MiB" and the message would say
# 16.0 is over 16.0. The exact bytes are what settle it.
t "  ...and the refusal carries exact bytes"   "$(printf '%s' "$out" | grep -cF "($((exact - 1)) bytes) edge limit")"  "1"
t "  ...on the measured side too"              "$(printf '%s' "$out" | grep -cF "($exact bytes) for")"                 "1"

# A MALFORMED limit must land where the SERVER lands. edge.envInt is TrimSpace ->
# Atoi -> `err || n <= 0` -> default, so cloud shrugs and enforces 16 MiB. Bash
# does not shrug: `-le` against a non-numeric operand is an error and the `||`
# branch fires, so before this was mirrored one typo in one variable refused
# every publish in the fleet, fail-CLOSED, against a limit never in force.
for bad in abc 0x10 1e9 0 -1 '1 6' 99999999999999999999999 ''; do
  rm -f "$tmp/calls"
  o=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      GATEWAY_BODY_LIMIT="$bad" bash "$SD" a-slug "$site" 2>&1)
  t "GATEWAY_BODY_LIMIT='$bad' -> 16 MiB, publishes" \
    "$(printf '%s' "$o" | grep -cF 'of the 16.0 MiB edge limit')"  "1"
done
# Atoi accepts a leading sign, so this one is VALID and must be honoured rather
# than discarded — a mirror that only ever falls back is not a mirror.
o=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
    SITE_JOBS=1 SITE_COMMIT=abc123 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
    GATEWAY_BODY_LIMIT=" +1 " bash "$SD" a-slug "$site" 2>&1)
t "a signed, padded limit is read as Atoi reads it" "$(printf '%s' "$o" | grep -cF '(1 bytes) edge limit')"  "1"

# The shape this was written about: a full prerender multiplied one site's object
# count until every push failed. That export is 627 objects, and on THIS lane it
# publishes — the bytes stream per file and the manifest for 627 keys is
# kilobytes, nowhere near 16 MiB. A guard that refused this would be worse than
# the failure it replaced.
wide="$tmp/wide"; mkdir -p "$wide"
i=0; while [ $i -lt 627 ]; do : > "$wide/page$i.html"; i=$((i + 1)); done
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=8 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      bash "$SD" a-slug "$wide" 2>&1); rc=$?
t "a 627-object export publishes"         "$rc"  "0"
t "  ...with every key in the manifest"   "$(jq -r '.keys|length' "$tmp/complete.body")"  "628"

# A deploy that cannot upload must leave cloud an honest terminal state rather
# than a deployment queued forever behind a build that is gone.
rm -f "$tmp/calls" "$tmp/complete.body"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="${ENQ/https:\/\/s3.test/https:\/\/s3.unknown}" T_DONE="$DONE" \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
# Non-zero, not a number: the upload loop is xargs, and a failed child is exit
# 123 on GNU and exit 1 on BSD. Pinning either one passes on the machine it was
# written on and reds on the other.
t "a failed upload fails the deploy"     "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "a failed upload is reported as error" "$(jq -r .status "$tmp/complete.body" 2>/dev/null)"  "error"

# --- 5xx is asked again, 4xx is not ------------------------------------------
# The Sites plane answers 5xx intermittently and a publish that died on one threw
# away a green build: hanzo.ai alternated failed/published/failed across one hour
# on `ensure project ... 503`, with sign and insights flapping beside it. What
# has to hold is the DISTINCTION — a 503 is "not now" and is worth repeating, a
# 403 is "no" and repeating it just spends four sleeps to print the same refusal.
#
# This shim counts calls to /v1/projects and answers 503 for the first two, so a
# pass proves the retry ran rather than that the first call happened to work.
# Already-provisioned site: GET /v1/projects/$slug returns 200 and POST
# /v1/projects is never called at all, avoiding transient HeadBucket 503s on
# steady-state deploys.
rm -f "$tmp/calls" "$tmp/n" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 SITE_REPO= \
      T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_5XX=9 bash "$SD" a-slug "$site" 2>&1); rc=$?
t "existing project checks GET first and skips POST"   "$rc"  "0"
t "  ...zero POST /v1/projects calls"                  "$(grep -c '^POST https://api.test/v1/projects$' "$tmp/calls")"  "0"
t "  ...checked GET /v1/projects/a-slug first"         "$(grep -c '^GET https://api.test/v1/projects/a-slug$' "$tmp/calls")"  "1"

# Brand-new site (GET answers 404): falls through to POST /v1/projects, where
# transient 503s are retried up to 5 times.
rm -f "$tmp/calls" "$tmp/n" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_COMMIT=abc123 SITE_REPO= \
      T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_OWN=404 T_5XX=2 bash "$SD" a-slug "$site" 2>&1); rc=$?
t "two 503s do not lose the build"      "$rc"  "0"
t "the 503s were retried, not ignored"  "$(cat "$tmp/n")"  "3"

# The other half. Without it "retry on 5xx" and "retry on anything" both pass,
# and the second spends four sleeps before printing a refusal it had at once.
rm -f "$tmp/calls" "$tmp/n" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_OWN=404 T_5XX=9 \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a plane that never recovers fails"   "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "it gives up rather than hammering"   "$(cat "$tmp/n")"  "5"

# --- the published bytes are read back ----------------------------------------
# The flip to live is not the end of a deploy: an object can be stored, reported
# live, and still not load. A HEAD is blind to that by construction — it never
# asks for a body — so bin/site downloads the live URL and compares what arrived
# against what was promised.
#
# That check had no case here at all, which is how the shim came to not know its
# address: every publish above walks the happy path, and a refused address reads
# as the deploy failing rather than as the wire being incomplete.
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=empty \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a live URL serving nothing fails"   "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "  ...and names it unreadable"       "$(printf '%s' "$out" | grep -c 'does not serve its own bytes')"  "1"

# The subtler half: a truncated object answers 200 with a body SHORTER than the
# content-length it promised. Reading only the status calls that a healthy
# deploy, so the comparison is the whole check — and it is reported per attempt,
# which is also what shows the retry ran.
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=short \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a short read fails the deploy"      "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "  ...reporting both counts, thrice" "$(printf '%s' "$out" | grep -c 'content-length promised')"  "3"

# A root that redirects once before a chunked page. The redirect promises its own
# 17 bytes; the page promises nothing. Comparing the page against the redirect's
# length failed a healthy publish of dev-hanzo-ai three times over.
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=redirected \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a redirect before the page publishes" "$rc"  "0"
t "  ...not calling it unreadable"       "$(printf '%s' "$out" | grep -c 'does not serve its own bytes')"  "0"

# A client preview answers 404 to everyone until its client signs off, so its
# release is read back from cloud's deployment record, with the credential that
# published it, rather than from the host.
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=unpublished \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
t "an unpublished preview publishes"       "$rc"  "0"
t "  ...read back from the deployment"     "$(grep -c '^GET https://api.test/v1/projects/a-slug/deployments/dep_x$' "$tmp/calls")"  "1"
t "  ...and from the project it serves"    "$(grep -c '^GET https://api.test/v1/projects/a-slug$' "$tmp/calls")"  "2"
t "  ...saying so"                         "$(printf '%s' "$out" | grep -c '^::notice::https://a-slug.hanzo.app answers 404')"  "1"
t "  ...not calling it unreadable"         "$(printf '%s' "$out" | grep -c 'does not serve its own bytes')"  "0"

# The record is the whole proof, so each way it can disagree fails the deploy:
# the record the run just wrote, changed in one field at a time.
rec=$(jq -c '{id:"dep_x", status, files, bytes}' "$tmp/complete.body")
for change in '.status = "error"' '.files -= 1' '.bytes += 1' '.id = "dep_y"' '{code:"unauthorized"}'; do
  rm -f "$tmp/calls"
  out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
        SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=unpublished \
        T_REC="$(jq -c "$change" <<<"$rec")" bash "$SD" a-slug "$site" 2>&1); rc=$?
  t "a record with $change fails"  "$([ "$rc" != 0 ] && echo failed)"  "failed"
done
rm -f "$tmp/calls"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=unpublished T_CURRENT=dep_y \
      bash "$SD" a-slug "$site" 2>&1); rc=$?
t "a project serving another release fails" "$([ "$rc" != 0 ] && echo failed)"  "failed"

# Only a 404 is read back from cloud. A sign-in in front of the host, or the
# plane failing, is a failure whatever the record says.
for back in signin unavailable; do
  rm -f "$tmp/calls"
  out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
        SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_BACK=$back \
        bash "$SD" a-slug "$site" 2>&1); rc=$?
  t "a host answering $back fails"           "$([ "$rc" != 0 ] && echo failed)"  "failed"
  t "  ...never asking cloud's record"      "$(grep -c '/deployments/dep_x$' "$tmp/calls")"  "0"
done

# --- incremental publish -----------------------------------------------------
# The diff is against the store: the plane lists the prefix with each object's
# MD5 etag, and only a key the listing lacks, or holds with other bytes, is sent.
# The completion still names EVERY key, or reconciliation would delete the rest.
inc="$tmp/inc"; mkdir -p "$inc/_next/static"
echo one > "$inc/index.html"; echo two > "$inc/about.html"; echo js > "$inc/_next/static/a.js"
md5of() { if command -v md5sum >/dev/null 2>&1; then md5sum < "$1" | cut -c1-32; else md5 -q "$1"; fi; }
held=$(jq -nc --arg i "$(md5of "$inc/index.html")" --arg a "$(md5of "$inc/about.html")" --arg j "$(md5of "$inc/_next/static/a.js")" \
  '{objects:[{key:"index.html",size:4,etag:$i},{key:"about.html",size:4,etag:$a},{key:"_next/static/a.js",size:3,etag:$j},{key:"gone.html",size:1,etag:"00"}]}')
echo changed > "$inc/about.html"
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/complete.body" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "an incremental publish succeeds"          "$rc"  "0"
t "  ...asks the plane what the prefix holds, then for proof" "$(grep -c '^GET https://api.test/v1/projects/a-slug/deployments/dep_x/objects$' "$tmp/calls")"  "2"
t "  ...uploads the changed page and the record" "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "2"
t "  ...which is about.html"                 "$(grep -c 'key=acme/a-slug/about.html' "$tmp/uploads")"  "1"
t "  ...but the completion names every key"  "$(jq -r '.keys|length' "$tmp/complete.body")"  "4"
t "  ...the record last"                     "$(tail -1 "$tmp/uploads" | grep -c 'key=acme/a-slug/_site/manifest.txt')"  "1"
# The record is bin/rollback's: sha-256 per key, sorted, every file but itself.
t "  ...its record is sha-256, sorted by key" "$(awk '{print substr($0, 67)}' "$inc/_site/manifest.txt" | LC_ALL=C sort -c 2>&1 && (cd "$inc" && sha256sum -c --quiet _site/manifest.txt) && echo sorted)"  "sorted"
t "  ...and says where its time went"        "$(printf '%s\n' "$out" | grep -c '^timing: scan [0-9.]*s, enqueue [0-9.]*s, hash [0-9.]*s, diff [0-9.]*s, upload [0-9.]*s, complete [0-9.]*s, readback [0-9.]*s$')"  "1"
# A key the store lacks is sent even though nothing in the export changed: the
# listing, not a record of a past publish, is what decides.
held_lost=$(jq -c '.objects |= map(select(.key != "_next/static/a.js"))' <<<"$held")
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held_lost" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "an asset the store lost is sent again"     "$(grep -c 'key=acme/a-slug/_next/static/a.js' "$tmp/uploads")"  "1"
t "  ...beside the changed page and the record" "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "3"
# Bytes the store holds under the key but not these bytes: sent.
held_stale=$(jq -c '(.objects[] | select(.key == "index.html") | .etag) = "0123456789abcdef0123456789abcdef"' <<<"$held")
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held_stale" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "other bytes under a key are replaced"      "$(grep -c 'key=acme/a-slug/index.html' "$tmp/uploads")"  "1"
# Regression: a freshly provisioned prefix answers 200 {"objects":[]} (0 held).
# With awk's `NR==FNR`, an empty first file left NR==FNR true for every line of
# the local hashes file, reporting "0 of N files are not in the store; 0 objects
# held" and skipping every upload until completion returned 409. Zero held
# objects must trigger a full upload immediately on the first pass.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD='{"objects":[]}' \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "empty store listing (0 objects held) publishes" "$rc"  "0"
t "  ...reports all files missing from store"      "$(printf '%s\n' "$out" | grep -c 'incremental: 3 of 3 files are not in the store as built; 0 objects held')"  "1"
t "  ...uploads every file + record immediately"   "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "4"
t "  ...completing once without a 409 repair"      "$(grep -c '/complete$' "$tmp/calls")"  "1"
# Same empty-held guard inside proven(): if the store holds 0 objects even after
# upload, proven() must fail closed rather than treating empty held as proven.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD='{"objects":[]}' T_LOSE=_next/static/a.js \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "empty store after upload fails proven() closed" "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "  ...never uploading pages before build output" "$(grep -c '\.html|' "$tmp/uploads")"  "0"

# A plane that does not list the prefix gets everything.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "no listing: the publish succeeds"          "$rc"  "0"
t "  ...and sends everything"                 "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "4"
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 SITE_FULL=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "SITE_FULL sends everything"                "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "4"
t "  ...listing only to prove the build output" "$(grep -c '/objects$' "$tmp/calls")"  "1"

# --- an incomplete release is not marked live ----------------------------------
# The plane lists the prefix at the completion and answers 409 while any key of
# the release is absent. What its listing then lacks is sent and the completion
# asked again. Here the first listing claims about.html with these bytes, so it is
# skipped; the completion says it is not there, and the later listings agree.
held_now=$(jq -c --arg a "$(md5of "$inc/about.html")" '(.objects[] | select(.key == "about.html") | .etag) = $a' <<<"$held")
held_gone=$(jq -c '.objects |= map(select(.key != "about.html"))' <<<"$held")
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held_now" T_HELD2="$held_gone" T_409=1 \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "a refused completion is repaired"          "$rc"  "0"
t "  ...completing twice"                     "$(grep -c '/complete$' "$tmp/calls")"  "2"
t "  ...saying why"                           "$(printf '%s\n' "$out" | grep -c 'the plane holds the release incomplete')"  "1"
t "  ...sending what the listing then lacks"  "$(grep -c 'key=acme/a-slug/about.html' "$tmp/uploads")"  "1"

# A page the store drops however often it is sent: three completions, each round
# sending it again, and then the publish fails rather than calling it live.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held" T_LOSE=about.html T_409=9 \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "a release that never completes fails"      "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "  ...after three completions, not more"    "$(grep -c '/complete$' "$tmp/calls")"  "4"
t "  ...each round sending what is missing"   "$(grep -c 'key=acme/a-slug/about.html' "$tmp/uploads")"  "3"
t "  ...and is marked error"                  "$(jq -r .status "$tmp/complete.body")"  "error"

# --- build output is proven before a page is sent --------------------------------
# A chunk the store does not hold after it was sent is sent once more; still
# missing, the publish stops before any page, so no reader gets a page whose
# scripts are not there.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held_lost" T_LOSE=_next/static/a.js \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "build output the store will not hold fails" "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "  ...sent twice"                            "$(grep -c 'key=acme/a-slug/_next/static/a.js' "$tmp/uploads")"  "2"
t "  ...and no page after it"                  "$(grep -c '\.html|' "$tmp/uploads")"  "0"
t "  ...naming it"                             "$(printf '%s\n' "$out" | grep -c 'not in the store after it was sent: _next/static/a.js')"  "1"
t "  ...and marked error, never live"          "$(jq -r .status "$tmp/complete.body")"  "error"
# Build output goes first, proven, then the rest: the order of the uploads says so.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held_lost" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
mkdir -p "$inc/_site"; echo '{"commit":"abc"}' > "$inc/_site/build.json"; echo pay > "$inc/pay.txt"
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test \
      SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_HELD="$held_lost" \
      bash "$SD" a-slug "$inc" 2>&1); rc=$?
t "build output, files, pages, then the record" "$(grep -o 'key=acme/a-slug/[^|]*' "$tmp/uploads" | sed 's|key=acme/a-slug/||' | tr '\n' ' ')"  "_next/static/a.js pay.txt about.html _site/build.json _site/manifest.txt "
rm -f "$inc/_site/build.json" "$inc/pay.txt"
t "  ...proven in between"                     "$(printf '%s\n' "$out" | grep -c '^proven: all 1 build-output files of the release are in the store')"  "1"

# --- copy from a sibling site ---------------------------------------------------
# Objects identical to the peer's are named in the completion for the plane to
# copy and are not uploaded; the page that differs is. Without the grant saying the
# plane copies, everything is uploaded, because a plane that ignores `copy` would
# leave those keys missing.
peer="$tmp/peer"; rm -rf "$peer"; cp -R "$inc" "$peer"
echo different > "$tmp/mine-index"; rm -rf "$tmp/mine"; cp -R "$inc" "$tmp/mine"; rm -f "$tmp/mine/index.html"; cp "$tmp/mine-index" "$tmp/mine/index.html"
ENQC="${ENQ/\"upload\":{/\"upload\":{\"copy\":true,}"
for grant in "$ENQC" "$ENQ"; do
  rm -f "$tmp/calls" "$tmp/uploads" "$tmp/complete.body"
  out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test SITE_COPY_FROM="peer-slug:$peer" \
        SITE_JOBS=1 T_DIR="$tmp" T_ENQ="$grant" T_DONE="$DONE" bash "$SD" a-slug "$tmp/mine" 2>&1); rc=$?
  if [ "$grant" = "$ENQC" ]; then
    t "copy: the publish succeeds"            "$rc"  "0"
    t "copy: identical objects are named"     "$(jq -r '.copy|length' "$tmp/complete.body")"  "2"
    t "copy: from the peer"                   "$(jq -r .copyFrom "$tmp/complete.body")"  "peer-slug"
    t "copy: the completion still names all"  "$(jq -r '.keys|length' "$tmp/complete.body")"  "4"
    t "copy: only the differing page is sent" "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "2"
  else
    t "no copy grant: everything is sent"     "$(wc -l < "$tmp/uploads" | tr -d ' ')"  "4"
    t "no copy grant: no copy in the body"    "$(jq -r 'has("copy")' "$tmp/complete.body")"  "false"
  fi
done

# --- a 409 on the create ----------------------------------------------------------
# Concurrent self-provision race (first GET 404 -> POST 409 -> re-check GET 200):
# this org holds the project, so publish to it. Another org's name (404 -> 409 -> 404):
# stop there, saying so.
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists" "$tmp/n" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test SITE_JOBS=1 \
      T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_OWN_FIRST=404 T_OWN=200 T_CREATE=409 bash "$SD" a-slug "$site" 2>&1); rc=$?
t "409 on a slug this org holds publishes"   "$rc"  "0"
t "  ...attempted POST /v1/projects after 404" "$(grep -c '^POST https://api.test/v1/projects$' "$tmp/calls")"  "1"
rm -f "$tmp/calls" "$tmp/uploads" "$tmp/c409" "$tmp/lists" "$tmp/n" "$tmp/g"
out=$(PATH="$shim:$PATH" HANZO_API=https://api.test HANZO_DEPLOY_TOKEN=sk-test SITE_JOBS=1 \
      T_DIR="$tmp" T_ENQ="$ENQ" T_DONE="$DONE" T_CREATE=409 T_OWN=404 \
      T_HELDBY='{"detail":"a-slug.hanzo.app is taken"}' bash "$SD" a-slug "$site" 2>&1); rc=$?
t "409 on a name another org holds fails"    "$([ "$rc" != 0 ] && echo failed)"  "failed"
t "  ...naming the holder's answer"          "$(printf '%s\n' "$out" | grep -c 'held by a project this key cannot reach: {"detail":"a-slug.hanzo.app is taken"}')"  "1"
t "  ...before any deployment opens"         "$(grep -c '/deployments$' "$tmp/calls")"  "0"

[ $fail -eq 0 ] && echo "PASS" || echo "FAIL"
exit $fail
