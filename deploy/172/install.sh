#!/usr/bin/env bash
#
# Ship an already-built rms image to 10.82.64.172:/app/rms and restart the stack
# there. Since 2026-12-25 the image travels through the registry that runs on
# 172 itself: push 10.82.64.172:5000/ops/rms:<tag> from here (anonymous,
# auth.type: none), pull it on the target, and only then replace the deployment
# files. 172 does not build and keeps no source.
#
#   IMAGE=10.82.64.172:5000/ops/rms:<tag> deploy/172/install.sh
#   deploy/172/install.sh --no-place     # push/pull using the remote files as-is
#                                         # (remote .env must already pin IMAGE)
#   deploy/172/install.sh --prune-all    # also `docker image prune -f` on the target
#   deploy/172/install.sh --force        # recreate the container even if nothing changed
#
# Makefile entry point: `make deploy-172` (builds, then calls this).
#
# Environment:
#   REMOTE=ops@10.82.64.172   DEST=/app/rms   IMAGE=<ref>  (required)
#   PUSH_RETRIES=3            retries for the push to the 172 registry
#   RMS_HTPASSWD_USER=admin   RMS_HTPASSWD_PASSWORD=<pw>
#       When a password is given, config/htpasswd is regenerated here (locally,
#       with the binary from the image, password on stdin) and installed on the
#       target when files are placed; the file then contains that single user.
#       Empty = leave the target's htpasswd alone. Skipped with --no-place.
#
# The target needs passwordless sudo: `ops` is not in the docker group and
# /app/rms is owned by root. Everything privileged runs as `sudo -n`.
#
# Order of operations:
#   1. push IMAGE to the 172 private registry (if the image exists locally),
#   2. pull IMAGE on 172 -- before touching any deployment file,
#   3. stage + place compose.yaml / .env / config/rms.yaml (with backups),
#   4. docker compose up -d --force-recreate when files or the image changed,
#   5. wait for healthy, verify the endpoint, prune the replaced image.
#
set -euo pipefail

REMOTE=${REMOTE:-ops@10.82.64.172}
DEST=${DEST:-/app/rms}
IMAGE=${IMAGE:-}
RMS_HTPASSWD_USER=${RMS_HTPASSWD_USER:-admin}
RMS_HTPASSWD_PASSWORD=${RMS_HTPASSWD_PASSWORD:-}
PUSH_RETRIES=${PUSH_RETRIES:-3}
# Host port the target publishes the content endpoint on (see deploy/172/.env).
# The caller's RMS_PORT_PRIMARY wins; otherwise the value pinned in .env is used
# (resolved after HERE below). Only the verification at the end needs it.
PORT=${RMS_PORT_PRIMARY:-}
REMOTE_HOST=${REMOTE#*@}

PLACE=1
PRUNE_ALL=0
FORCE=0
for arg in "$@"; do
	case "$arg" in
		--no-place) PLACE=0 ;;
		--prune-all) PRUNE_ALL=1 ;;
		--force) FORCE=1 ;;
		-h | --help)
			awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "${BASH_SOURCE[0]}"
			exit 0
			;;
		*)
			echo "install.sh: unknown argument: $arg" >&2
			exit 2
			;;
	esac
done

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)

if [ -z "$PORT" ]; then
	PORT=$(sed -n 's/^RMS_PORT_PRIMARY=//p' "$HERE/.env" | head -1)
fi
PORT=${PORT:-5000}

[ -n "$IMAGE" ] || { echo "install.sh: IMAGE=<ref> is required (e.g. make deploy-172)" >&2; exit 1; }
command -v ssh >/dev/null || { echo "install.sh: ssh is required" >&2; exit 1; }
command -v scp >/dev/null || { echo "install.sh: scp is required" >&2; exit 1; }
command -v docker >/dev/null || { echo "install.sh: docker is required" >&2; exit 1; }

STAGE=""
LOCAL="$ROOT/dist/.stage-$$"
mkdir -p "$LOCAL"
cleanup() {
	rm -rf "$LOCAL"
	if [ -n "${STAGE:-}" ]; then
		ssh -o BatchMode=yes -o ConnectTimeout=10 "$REMOTE" "rm -rf '$STAGE'" >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT

# 1. Push first: 172 pulls the image back from its own registry.
if docker image inspect "$IMAGE" >/dev/null 2>&1; then
	echo "==> docker push $IMAGE"
	attempt=0
	until docker push "$IMAGE"; do
		attempt=$((attempt + 1))
		if [ "$attempt" -ge "$PUSH_RETRIES" ]; then
			echo "install.sh: push failed for $IMAGE after $attempt attempts" >&2
			exit 1
		fi
		echo "!! push of $IMAGE failed - retrying (attempt $((attempt + 1))/$PUSH_RETRIES); blobs that landed are skipped" >&2
		sleep 5
	done
else
	echo "==> $IMAGE is not present locally; expecting it to be already pushed to the registry"
fi

# 2. Pull on the target before the config files change. A failure here leaves
#    the old deployment untouched.
echo "==> docker pull $IMAGE on $REMOTE (before touching deployment files)"
ssh "$REMOTE" "sudo -n docker pull '$IMAGE'"

# The staged .env pins the image tag that was just pulled on the target.
sed "s|^RMS_IMAGE=.*|RMS_IMAGE=$IMAGE|" "$HERE/.env" > "$LOCAL/.env"

HAS_HTPASSWD=0
if [ -n "$RMS_HTPASSWD_PASSWORD" ]; then
	if [ "$PLACE" = 0 ]; then
		echo "==> --no-place: skipping htpasswd generation (it would not be installed)"
	else
		echo "==> generate htpasswd for '$RMS_HTPASSWD_USER' (password on stdin, never in argv)"
		docker image inspect "$IMAGE" >/dev/null 2>&1 \
			|| { echo "install.sh: generating htpasswd needs $IMAGE in the local docker daemon" >&2; exit 1; }
		# Run the binary out of the image, so the hash is produced by rms itself and
		# stays compatible. The container runs as this caller, so the file lands
		# owned by us and can be shipped as-is.
		printf '%s' "$RMS_HTPASSWD_PASSWORD" |
			docker run --rm -i --user "$(id -u):$(id -g)" -v "$LOCAL":/out \
				--entrypoint /usr/local/bin/rms "$IMAGE" \
				htpasswd add --file /out/htpasswd --user "$RMS_HTPASSWD_USER" >/dev/null
		[ -s "$LOCAL/htpasswd" ] || { echo "install.sh: htpasswd generation produced nothing" >&2; exit 1; }
		echo "    $(cut -d: -f1 "$LOCAL/htpasswd" | tr '\n' ' ')"
		HAS_HTPASSWD=1
	fi
fi

# 3. Stage the deployment files on the target (ops can write /tmp; the root
#    script below moves them into place after the pull has succeeded).
if [ "$PLACE" = 1 ]; then
	STAGE=$(ssh "$REMOTE" 'mktemp -d /tmp/rms-deploy.XXXXXX')
	[ -n "$STAGE" ] || { echo "install.sh: could not create a staging directory on $REMOTE" >&2; exit 1; }
	echo "==> stage deployment files for $REMOTE:$DEST ($STAGE)"
	scp -q -p "$HERE/compose.yaml" "$LOCAL/.env" "$HERE/rms.yaml" "$REMOTE:$STAGE/"
	if [ "$HAS_HTPASSWD" = 1 ]; then
		scp -q -p "$LOCAL/htpasswd" "$REMOTE:$STAGE/htpasswd"
	fi
fi

echo "==> install + restart on $REMOTE (sudo -n, runs as root)"
ssh "$REMOTE" sudo -n bash -s -- "$DEST" "$IMAGE" "${STAGE:--}" "$PLACE" "$HAS_HTPASSWD" "$PRUNE_ALL" "$FORCE" <<'REMOTE_SCRIPT'
	set -euo pipefail
	DEST=$1; IMAGE=$2; STAGE=$3; PLACE=$4; HAS_HTPASSWD=$5; PRUNE_ALL=$6; FORCE=$7
	if [ "$STAGE" = "-" ]; then STAGE=""; fi
	ts=$(date +%Y%m%d-%H%M%S)

	cleanup_remote() {
		if [ -n "${STAGE:-}" ]; then rm -rf "$STAGE"; fi
	}
	trap cleanup_remote EXIT

	docker image inspect "$IMAGE" >/dev/null 2>&1 \
		|| { echo "!! $IMAGE is not present on this host; the pull failed?" >&2; exit 1; }

	mkdir -p "$DEST/config"

	# Validate the staged files before replacing the live ones: a bad rms.yaml
	# (for example a non-loopback admin listener without credentials) or a bad
	# compose file must fail here, while the old deployment is still intact.
	if [ "$PLACE" = 1 ]; then
		echo "==> validate staged config before replacing live files"
		# The staged rms.yaml is 0600 (owned by ops) until it is placed; run the
		# validation container as root so uid 65532 inside the image can read it.
		docker run --rm --user 0:0 --env-file "$STAGE/.env" -v "$STAGE/rms.yaml:/etc/rms/rms.yaml:ro" "$IMAGE" \
			config validate --config /etc/rms/rms.yaml >/dev/null
		docker compose --project-directory "$DEST" --env-file "$STAGE/.env" \
			-f "$STAGE/compose.yaml" config -q
	fi

	# The tag the target is running now, remembered so it can be pruned once the
	# new one is up.
	prev_image=""
	if [ -f "$DEST/.env" ]; then
		prev_image=$(sed -n 's/^RMS_IMAGE=//p' "$DEST/.env" | head -1)
	fi
	if [ -n "$prev_image" ]; then echo "    currently pinned: $prev_image"; fi

	# place <src> <dst> <mode>; sets `changed` when it really replaced something,
	# because a container only picks up a new rms.yaml / .env / compose.yaml at
	# create time (compose does not watch mounted files).
	changed=0
	place() {
		src=$1; dst=$2; mode=$3
		mkdir -p "$(dirname "$dst")"
		if [ -f "$dst" ] && cmp -s "$src" "$dst"; then
			echo "    unchanged $dst"
			return 0
		fi
		if [ -f "$dst" ]; then
			cp -p "$dst" "$dst.bak-$ts"
			echo "    backed up $dst -> $dst.bak-$ts"
		fi
		cp "$src" "$dst"
		chmod "$mode" "$dst"
		echo "    placed $dst"
		changed=1
	}

	if [ "$PLACE" = 1 ]; then
		echo "==> install files into $DEST"
		place "$STAGE/compose.yaml" "$DEST/compose.yaml" 0644
		place "$STAGE/.env" "$DEST/.env" 0600
		place "$STAGE/rms.yaml" "$DEST/config/rms.yaml" 0644
		if [ "$HAS_HTPASSWD" = 1 ]; then
			place "$STAGE/htpasswd" "$DEST/config/htpasswd" 0600
		fi
	else
		echo "==> --no-place: keeping the files already in $DEST"
	fi

	desired_image=$(sed -n 's/^RMS_IMAGE=//p' "$DEST/.env" 2>/dev/null | head -1 || true)
	if [ "$desired_image" != "$IMAGE" ]; then
		echo "!! $DEST/.env pins '$desired_image', not '$IMAGE'; rerun without --no-place" >&2
		exit 1
	fi

	echo "==> permissions (container runs as uid 65532)"
	mkdir -p "$DEST/data"
	chown -R 65532:65532 "$DEST/data"
	if [ -f "$DEST/config/rms.yaml" ]; then chmod 0644 "$DEST/config/rms.yaml"; fi
	if [ -f "$DEST/config/htpasswd" ]; then
		chown root:65532 "$DEST/config/htpasswd"
		chmod 0640 "$DEST/config/htpasswd"
	fi
	ls -ld "$DEST" "$DEST/data" "$DEST/config"; ls -l "$DEST/config/"

	# Recreate when a file changed OR the pulled image is not the one running.
	cur_image=$(docker inspect -f '{{.Config.Image}}' rms 2>/dev/null || true)
	cur_image_id=$(docker inspect -f '{{.Image}}' rms 2>/dev/null || true)
	new_image_id=$(docker image inspect -f '{{.Id}}' "$IMAGE")
	need_recreate=0
	if [ "$changed" = 1 ] || [ "$FORCE" = 1 ]; then need_recreate=1; fi
	if [ "$cur_image" != "$IMAGE" ] || [ "$cur_image_id" != "$new_image_id" ]; then need_recreate=1; fi
	cd "$DEST"
	if [ "$need_recreate" = 1 ]; then
		echo "==> docker compose up -d --force-recreate"
		docker compose up -d --force-recreate
	else
		echo "==> docker compose up -d"
		docker compose up -d
	fi

	port=$(sed -n 's/^RMS_PORT_PRIMARY=//p' "$DEST/.env" | head -1)
	port=${port:-5000}
	echo "==> waiting for the container to become healthy"
	state=none
	for _ in $(seq 1 40); do
		state=$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' rms 2>/dev/null || echo none)
		[ "$state" = healthy ] && break
		sleep 3
	done
	echo "    container state: $state"
	docker compose ps
	curl -s -m 15 -o /dev/null -w "    http://127.0.0.1:$port/v2/ -> %{http_code} (200 = auth disabled, 401 = htpasswd challenge)\n" "http://127.0.0.1:$port/v2/" || true
	admin_port=$(sed -n 's/^RMS_ADMIN_PORT=//p' "$DEST/.env" | head -1)
	admin_port=${admin_port:-9101}
	admin_bind=$(sed -n 's/^RMS_ADMIN_BIND=//p' "$DEST/.env" | head -1)
	if [ -z "$admin_bind" ] || [ "$admin_bind" = "0.0.0.0" ]; then admin_bind=127.0.0.1; fi
	admin_url="http://$admin_bind:$admin_port/"
	if curl -s -o /dev/null -m 5 "$admin_url"; then
		acode=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "$admin_url" || true)
		echo "    $admin_url -> $acode (401 = admin Basic challenge)"
	fi
	docker exec rms /usr/local/bin/rms version || true
	[ "$state" = healthy ] || { echo "!! container is not healthy; keeping the previous image and the .bak-$ts files" >&2; exit 1; }

	echo "==> prune the image this update replaced + the old build-era tags"
	prune_list=$(printf '%s\n' "$prev_image" $(docker images --format '{{.Repository}}:{{.Tag}}' | grep -E '^(rms:|rms\.majorc\.eu\.org/me/rms:)' || true) | sed '/^$/d' | sort -u)
	for img in $prune_list; do
		[ -n "$img" ] || continue
		[ "$img" = "$IMAGE" ] && continue
		if docker image rm "$img" >/dev/null 2>&1; then
			echo "    removed image $img"
		else
			echo "    kept image $img (in use or already gone)"
		fi
	done
	if [ "$PRUNE_ALL" = 1 ]; then
		docker image prune -f
	fi

	echo "==> $DEST now contains:"
	ls -A "$DEST"
REMOTE_SCRIPT

STAGE=""
echo "==> verify from here (through the SASE link)"
code=$(curl -s -o /dev/null -m 15 -w '%{http_code}' "http://$REMOTE_HOST:$PORT/v2/" || echo 000)
echo "    anonymous /v2/ -> $code (200 = auth.type none, 401 = htpasswd challenge)"

echo
echo "done. $REMOTE runs $IMAGE (pushed to and pulled from the 172 registry)"
