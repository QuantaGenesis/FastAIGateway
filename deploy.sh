#!/bin/sh
# Standalone Linux installer. The active release records the deployment mode and address.
set +x
set -eu
umask 077

repo=https://github.com/QuantaGenesis/FastAIGateway
name=${FASTGATEWAY_CONTAINER:-fastaigateway}
case "$name" in ''|[!a-zA-Z0-9]*|*[!a-zA-Z0-9_.-]*) echo "Invalid container name" >&2; exit 2;; esac
home_dir=${FASTGATEWAY_HOME:-${XDG_DATA_HOME:-"$HOME/.local/share"}/fastaigateway/$name}
die() { echo "deploy: $*" >&2; exit 1; }
usage() {
    printf '%s\n' 'Usage: sh deploy.sh [passwd]' \
        '  sh deploy.sh         Install or upgrade the gateway' \
        '  sh deploy.sh passwd  Reset the admin password of this installation'
}
action=deploy
case "$#:${1:-}" in
    0:) ;;
    1:passwd) action=passwd;;
    1:-h|1:--help) usage; exit 0;;
    *) usage >&2; exit 2;;
esac
command -v flock >/dev/null || die "Missing flock"
if [ "$action" = passwd ]; then
    [ -d "$home_dir" ] || die "No installation found at $home_dir"
else
    wait_seconds=${FASTGATEWAY_WAIT_SECONDS:-180}
    case "$wait_seconds" in ''|*[!0-9]*|0) die "Expected positive FASTGATEWAY_WAIT_SECONDS";; esac
    command -v curl >/dev/null || die "Missing curl"
fi
mkdir -p "$home_dir"
home_dir=$(cd "$home_dir" && pwd -P)
exec 9>"$home_dir/lock"
flock -n 9 || die "Another deployment is in progress"

# Empty input accepts the displayed default, including on an unattended install.
answer() {
    printf '%s [%s]: ' "$1" "$2" >&2
    IFS= read -r reply || reply=
    reply=${reply:-$2}
}
choose_mode() {
    if [ -n "${FASTGATEWAY_MODE:-}" ]; then
        case "$FASTGATEWAY_MODE" in docker|native) mode=$FASTGATEWAY_MODE; return;; esac
        die "FASTGATEWAY_MODE must be docker or native"
    fi
    default_mode=docker
    command -v docker >/dev/null || default_mode=native
    while :; do
        answer 'Deployment mode (1 = Docker, 2 = native)' "$default_mode"
        case "$reply" in 1|docker|Docker) mode=docker; return;; 2|native|direct) mode=native; return;; esac
        echo "Choose 1 or 2." >&2
    done
}
bind_address() (
    addr=$1
    case "$addr" in
        \[*\]) addr=${addr#\[}; addr=${addr%\]} ;;
        *:*) ;;
        *[!0-9.]*)
            command -v ip >/dev/null || exit 1
            addr=$(ip -o addr show dev "$addr" 2>/dev/null | awk '
                $3=="inet" {split($4,a,"/"); print a[1]; got=1; exit}
                $3=="inet6" && $0 !~ /scope link/ && !v6 {split($4,a,"/"); v6=a[1]}
                END {if (!got && v6) print v6}')
            ;;
    esac
    printf '%s\n' "$addr" | awk '
        function ipv4(v, a,i) {
            if (split(v,a,"[.]") != 4) return 0
            for (i=1;i<=4;i++) if (a[i] !~ /^(0|[1-9][0-9]*)$/ || a[i]+0>255) return 0
            return 1
        }
        !/:/ {if (!ipv4($0)) exit 1; print; next}
        {
            n=split($0,a,":"); groups=0; compressed=index($0,"::")
            if ($0 ~ /:::/ || (compressed && index(substr($0,compressed+2),"::"))) exit 1
            if ($0 ~ /^:[^:]/ || $0 ~ /[^:]:$/) exit 1
            for (i=1;i<=n;i++) if (length(a[i])) {
                if (i==n && ipv4(a[i])) groups+=2
                else if (length(a[i])<=4 && a[i] ~ /^[[:xdigit:]]+$/) groups++
                else exit 1
            }
            if (compressed ? groups>=8 : groups!=8) exit 1
            print
        }'
)
configure_address() {
    default_bind=${FASTGATEWAY_BIND:-$bind}
    default_port=${FASTGATEWAY_PORT:-$port}
    while :; do
        answer 'IP address or network interface name' "$default_bind"
        if bind=$(bind_address "$reply"); then break; fi
        [ "$reply" != "$default_bind" ] || die "Invalid bind address: $reply"
        echo "Enter an IPv4 address, an IPv6 address, or a network interface name on this host." >&2
    done
    while :; do
        answer 'TCP port' "$default_port"
        if port=$(printf '%s\n' "$reply" | awk '/^[0-9]+$/ && $0+0>=1 && $0+0<=65535 {print $0+0; ok=1} END {exit !ok}'); then break; fi
        [ "$reply" != "$default_port" ] || die "Invalid port: $reply"
        echo "Enter a port number from 1 to 65535." >&2
    done
}
bootstrap_password=
read_secret() {
    if [ -t 0 ]; then
        tty_state=$(stty -g) || die "Cannot read terminal settings"
        trap 'stty "$tty_state"; printf "\n" >&2; exit 1' HUP INT TERM
        stty -echo || die "Cannot hide password input"
    fi
    printf '%s: ' "$1" >&2
    read_status=0
    IFS= read -r secret || read_status=1
    if [ -t 0 ]; then
        stty "$tty_state" || die "Cannot restore terminal settings"
        trap - HUP INT TERM
    fi
    printf '\n' >&2
    return "$read_status"
}
prompt_password() {
    prompt='New admin password'
    if [ "$1" = install ]; then prompt='Admin password (press Enter to generate one)'; fi
    first=true
    while :; do
        if ! read_secret "$prompt"; then
            # Preserve unattended first installs with stdin redirected from /dev/null.
            if [ "$1" = install ] && [ "$first" = true ] && [ ! -t 0 ] && [ -z "$secret" ]; then return; fi
            die "Password entry cancelled"
        fi
        first=false
        if [ -z "$secret" ]; then
            if [ "$1" = install ]; then return; fi
            echo "Enter a nonempty password." >&2
            continue
        fi
        if [ "$(printf '%s' "$secret" | wc -c)" -gt 72 ]; then
            echo "The admin password exceeds bcrypt's 72-byte limit. Try again." >&2
            continue
        fi
        if [ "$1" = install ]; then
            new_password=$secret
            read_secret 'Confirm admin password' || die "Password confirmation cancelled"
            if [ "$secret" != "$new_password" ]; then
                unset secret new_password
                echo "Passwords do not match. Try again." >&2
                continue
            fi
            unset new_password
        fi
        bootstrap_password=$secret
        unset secret
        return
    done
}
ask_password() {
    echo "After installation, run sh deploy.sh passwd to reset the admin password." >&2
    if [ -n "${1:-}" ]; then
        printf 'Importing from %s. Using the existing admin credentials.\n' "$1" >&2
        return
    fi
    if [ -n "${FASTGATEWAY_ADMIN_PASSWORD:-}" ]; then
        echo "Using the admin password supplied by FASTGATEWAY_ADMIN_PASSWORD." >&2
        bootstrap_password=$FASTGATEWAY_ADMIN_PASSWORD
        [ "$(printf '%s' "$bootstrap_password" | wc -c)" -le 72 ] || die "The admin password exceeds bcrypt's 72-byte limit"
    else
        prompt_password install
    fi
}

inspect() { docker container inspect --format "$2" "$1"; }
exists() { docker container inspect "$1" >/dev/null 2>&1; }
running() { [ "$(inspect "$1" '{{.State.Running}}')" = true ]; }
generation() { inspect "$1" '{{index .Config.Labels "io.fastgateway.generation"}}'; }
healthy() {
    n=0
    while [ "$n" -lt "$wait_seconds" ]; do
        status=$(inspect "$1" '{{.State.Status}}/{{if .State.Health}}{{.State.Health.Status}}{{end}}') || return 1
        case "$status" in running/healthy) return 0;; running/starting) ;; *) return 1;; esac
        sleep 1
        n=$((n+1))
    done
    return 1
}
# Use the executable, including a gateway launched with docker exec under an Alpine shell.
gateway_pid() {
    docker exec "$1" sh -c '
        for f in /proc/[0-9]*/exe; do
            case "$(readlink "$f")" in */fastgateway|*/fastgateway-linux-*)
                p=${f#/proc/}; echo "${p%/exe}";;
            esac
        done'
}

version_for_digest() (
    digest=$1
    target=$(docker run --rm --network none --entrypoint sha256sum "$image" /usr/local/bin/fastgateway)
    if [ "$digest" = "${target%% *}" ]; then echo "$tag"; exit 0; fi
    api='https://api.github.com/repos/QuantaGenesis/FastAIGateway/releases?per_page=100'
    # shellcheck disable=SC2016
    query='.[] | select(any(.assets[]; .digest == $d)) | .tag_name'
    if command -v jq >/dev/null; then
        found=$(curl -fsSL --max-time 30 "$api" | jq -r --arg d "sha256:$digest" "$query" | head -1)
    else
        found=$(docker run --rm --entrypoint sh "$image" -ec '
            apk add --no-cache jq >&2; wget -T 30 -qO /tmp/releases "$1"
            jq -r --arg d "$2" "$3" /tmp/releases | head -1' sh "$api" "sha256:$digest" "$query") || found=
    fi
    echo "${found:-unversioned (sha256 $digest)}"
)

# pending is published before the first stop. Recovery can also run after a host reboot.
recover() {
    dir=$(readlink "$home_dir/pending") || return 0
    docker info --format '{{.OSType}}' >/dev/null || return 1
    old_id=$(cat "$dir/old-id") || return 1
    trial=$(cat "$dir/trial") || return 1
    if exists "$trial" && [ "$(generation "$trial")" = "$dir" ]; then
        docker rm -f "$trial" >/dev/null || return 1
    fi
    if [ "$(readlink "$home_dir/current" || :)" != "$dir" ]; then
        if exists "$name" && [ "$(generation "$name")" = "$dir" ]; then
            if healthy "$name"; then
                commit_current "$dir" || return 1
            else
                docker rm -f "$name" >/dev/null || return 1
            fi
        fi
    fi
    if [ "$(readlink "$home_dir/current" || :)" = "$dir" ]; then
        if [ -n "$old_id" ] && exists "$old_id"; then docker rm "$old_id" >/dev/null || return 1; fi
    elif [ -n "$old_id" ]; then
        exists "$old_id" || { echo "Missing previous container $old_id" >&2; return 1; }
        old_name=$(cat "$dir/old-name")
        if [ "$(inspect "$old_id" '{{.Name}}')" != "/$old_name" ]; then docker rename "$old_id" "$old_name" || return 1; fi
        if [ -f "$dir/was-running" ]; then
            running "$old_id" || docker start "$old_id" >/dev/null || return 1
            if [ -f "$dir/manual-args" ] && [ -z "$(gateway_pid "$old_id")" ]; then
                xargs -0 docker exec -d --env-file "$dir/manual.env" -w "$(cat "$dir/old-cwd")" "$old_id" < "$dir/manual-args" || return 1
            fi
            if [ -f "$dir/had-gateway" ]; then
                n=0
                until docker exec "$old_id" wget -q -O /dev/null "http://127.0.0.1:$(cat "$dir/internal-port")/admin" 2>/dev/null; do
                    n=$((n+1)); [ "$n" -lt 45 ] || return 1; sleep 1
                done
            fi
        fi
        echo "Restored $old_name with its original data." >&2
    fi
    rm "$home_dir/pending"
}
commit_current() {
    ln -sfn "$1" "$home_dir/current.new" && mv -Tf "$home_dir/current.new" "$home_dir/current"
}
endpoint() {
    case "$1" in *:*) printf '[%s]:%s\n' "$1" "$2";; *) printf '%s:%s\n' "$1" "$2";; esac
}
# Check executable identity before signaling a saved PID; Linux can reuse PIDs.
native_pid() (
    p=$(cat "$1/pid" 2>/dev/null) || exit 1
    case "$p" in ''|*[!0-9]*) exit 1;; esac
    [ "$(readlink "/proc/$p/exe")" = "$1/fastgateway" ] || exit 1
    printf '%s\n' "$p"
)
native_ready() (
    p=$(native_pid "$1") || exit 1
    host=$2; expected=$3
    # Find this process's own listener. A different HTTP server on the requested
    # port must not pass the check while SQLite migration is still running.
    set -- /proc/net/tcp
    if [ -r /proc/net/tcp6 ]; then set -- "$@" /proc/net/tcp6; fi
    hex=$(for fd in /proc/"$p"/fd/*; do readlink "$fd" || :; done | awk '
        FILENAME=="-" {if (sub(/^socket:\[/,"")) {sub(/\]$/,""); own[$0]=1}; next}
        $4=="0A" && ($10 in own) {split($2,a,":"); print a[2]; exit}' - "$@")
    [ -n "$hex" ] || exit 1
    listen_port=$(printf '%d' "0x$hex")
    [ "$expected" = 0 ] || [ "$listen_port" = "$expected" ] || exit 1
    case "$host" in 0.0.0.0) host=127.0.0.1;; ::) host=::1;; esac
    curl --noproxy '*' -fsS --max-time 2 "http://$(endpoint "$host" "$listen_port")/admin" >/dev/null 2>&1
)
# Consume stdout/stderr as bytes. dd writes short pipe reads immediately,
# including the first-boot password, and never buffers a whole line.
native_log() (
    file=$1
    limit=5242880
    # A private probe and the public listener can write to this release in succession.
    exec 8>"$file.lock" || exit 1
    flock -x 8 || exit 1
    size=$(wc -c < "$file") || exit 1
    if [ "$size" -gt "$limit" ]; then
        # A stopped installation may have an oversized log from an older installer.
        tail -c "$limit" "$file" > "$file.tmp" && mv -f "$file.tmp" "$file" || exit 1
        size=$limit
    fi
    while :; do
        if [ "$size" -eq "$limit" ]; then
            mv -f "$file" "$file.1" || exit 1
            size=0
        fi
        space=$((limit - size))
        block=65536
        if [ "$space" -lt "$block" ]; then block=$space; fi
        dd bs="$block" count="$((space / block))" >> "$file" 2>/dev/null || exit 1
        next=$(wc -c < "$file") || exit 1
        [ "$next" -gt "$size" ] || exit 0
        size=$next
    done
)

native_start() (
    release=$1; host=$2; listen_port=$3
    cd "$release/data" || exit 1
    address=$(endpoint "$host" "$listen_port")
    # Close the deploy lock in the daemon. Record its PID before exec so a
    # subsequent run can recover even if the installer is interrupted.
    : >> "$release/gateway.log" || exit 1
    (
        trap '' HUP
        # shellcheck disable=SC2016
        FASTGATEWAY_LISTEN=$address FASTGATEWAY_DB="$release/data/fastgateway.db" FASTGATEWAY_ADMIN_PASSWORD=${4:-} \
            setsid nohup sh -ec '
                unset FASTGATEWAY_MASTER_KEY
                if [ -f "$1/key-env" ]; then
                    FASTGATEWAY_MASTER_KEY=$(cat "$1/key-env")
                    export FASTGATEWAY_MASTER_KEY
                fi
                echo "$$" > "$1/pid"
                exec "$1/fastgateway" -config config.yaml' sh "$release" 2>&1 |
            while ! native_log "$release/gateway.log"; do
                # Keep the pipe open on a disk error. Retry on further output
                # and leave on EOF when the gateway stops.
                discarded=$(dd bs=65536 count=1 2>/dev/null | wc -c)
                [ "$discarded" -gt 0 ] || break
            done
    ) </dev/null >/dev/null 2>&1 9>&- &
    child=$!
    n=0
    while kill -0 "$child" 2>/dev/null && [ "$n" -lt "$wait_seconds" ]; do
        if native_ready "$release" "$host" "$listen_port"; then exit 0; fi
        sleep 1; n=$((n+1))
    done
    echo "Gateway failed to start. See $release/gateway.log" >&2
    exit 1
)
native_stop() (
    p=$(native_pid "$1") || exit 0
    kill -TERM "$p" || exit 1
    n=0
    while native_pid "$1" >/dev/null; do
        [ "$n" -lt 45 ] || exit 1
        sleep 1; n=$((n+1))
    done
)
start_saved() {
    native_start "$1" "$(cat "$1/bind")" "$(cat "$1/port")"
}
native_recover() (
    staged=$(readlink "$home_dir/pending") || exit 0
    old_release=$(cat "$staged/previous") || exit 1
    if [ "$(readlink "$home_dir/current" || :)" != "$staged" ]; then
        if [ -f "$staged/public" ] && native_ready "$staged" "$(cat "$staged/bind")" "$(cat "$staged/port")"; then
            commit_current "$staged" || exit 1
        else
            native_stop "$staged" || exit 1
            if [ -f "$staged/was-running" ] && ! native_pid "$old_release" >/dev/null; then
                start_saved "$old_release" || exit 1
            fi
        fi
    fi
    rm "$home_dir/pending"
)
finish_native() {
    rc=$?
    trap - EXIT HUP INT TERM
    native_recover || die "Recovery pending in $home_dir"
    exit "$rc"
}
native_key_hash() {
    if [ -f "$1/master.key" ]; then sha256sum < "$1/master.key"; else echo external; fi
}
latest_tag() {
    redirect=$(curl -fsSI --retry 2 --connect-timeout 10 --max-time 45 -o /dev/null -w '%{redirect_url}' "$repo/releases/latest") || return 1
    case "$redirect" in "$repo/releases/tag/"*) printf '%s\n' "${redirect##*/}" | grep -Ex 'v[0-9]+\.[0-9]+\.[0-9]+';; *) return 1;; esac
}
download_linux_binary() (
    cd "$1"
    asset="fastgateway-linux-$2"; url="$repo/releases/download/$3"
    curl -fsSL --retry 2 -o SHA256SUMS "$url/SHA256SUMS"
    curl -fsSL --retry 2 -o "$asset" "$url/$asset"
    awk -v f="$asset" '$2==f {print; n++} END {exit n!=1}' SHA256SUMS > selected
    sha256sum -c selected
    chmod 700 "$asset"; mv "$asset" fastgateway; rm selected SHA256SUMS
)

# Run just the password command under the deployment's OS identity and config.
# A disposable Docker process can also open the volume of a stopped container.
run_password_tool() (
    if [ "$mode" = native ]; then
        cd "$previous/data" || exit 1
        FASTGATEWAY_ADMIN_PASSWORD='' FASTGATEWAY_DB="$previous/data/fastgateway.db" \
            exec "${helper_dir:-$previous}/fastgateway" -config config.yaml "$@"
    fi
    set -- "$password_image" -config "$password_config" "$@"
    if [ -n "$helper_dir" ]; then
        set -- --mount "type=bind,src=$helper_dir/fastgateway,dst=/usr/local/bin/fastgateway,readonly" "$@"
    fi
    docker run --rm -i --network none --read-only --volumes-from "$container_id" \
        --user "$password_user" --workdir /app --env-file "$previous/gateway.env" \
        -e "FASTGATEWAY_DB=$password_db" --entrypoint /usr/local/bin/fastgateway "$@"
)
change_password() {
    [ -z "$pending" ] || die "An interrupted deployment needs recovery. Run sh deploy.sh first."
    [ -n "$previous" ] && [ -d "$previous/data" ] || die "No managed installation found at $home_dir"
    mode=docker
    if [ -f "$previous/mode" ]; then mode=$(cat "$previous/mode"); fi
    helper_dir=
    case "$mode" in
        docker)
            command -v docker >/dev/null || die "Missing docker"
            container_id=$(inspect "$name" '{{.Id}}') || die "Cannot find the installed container $name"
            [ "$(generation "$container_id")" = "$previous" ] || die "Container $name does not belong to this installation"
            password_image=$(inspect "$container_id" '{{.Image}}')
            password_config=$(cat "$previous/config"); password_db=$(cat "$previous/db"); password_user=$(cat "$previous/user")
            if inspect "$container_id" '{{range .Config.Env}}{{println .}}{{end}}' | grep -q '^FASTGATEWAY_ADMIN_PASSWORD=.'; then
                die "Remove the startup password from the container environment and recreate it before changing the password"
            fi
            ;;
        native) ;;
        *) die "Unknown deployment mode: $mode";;
    esac
    flags=$(run_password_tool -h </dev/null 2>&1) || die "Cannot run the installed gateway to check password support"
    prompt_password change
    if ! printf '%s\n' "$flags" | grep -Eq '^[[:space:]]*-set-admin-password([[:space:]]|$)'; then
        # Older releases already read the hash on each login. Use the password
        # command from a verified release without upgrading the running server.
        echo "Fetching a password helper for this older gateway..." >&2
        if [ "$mode" = docker ]; then
            arch=$(docker image inspect --format '{{.Architecture}}' "$password_image")
        else
            arch=$(uname -m)
        fi
        case "$arch" in amd64|x86_64) arch=amd64;; arm64|aarch64) arch=arm64;; *) die "Unsupported CPU architecture: $arch";; esac
        helper_tag=$(latest_tag) || die "Cannot resolve the latest gateway release"
        helper_dir=$(mktemp -d "$home_dir/passwd.XXXXXXXX")
        trap 'rm -rf "$helper_dir"' EXIT
        trap 'exit 1' HUP INT TERM
        download_linux_binary "$helper_dir" "$arch" "$helper_tag"
        if [ "$mode" = docker ]; then chmod 755 "$helper_dir/fastgateway"; fi
        flags=$(run_password_tool -h </dev/null 2>&1) || die "Cannot start the password helper"
        printf '%s\n' "$flags" | grep -Eq '^[[:space:]]*-set-admin-password([[:space:]]|$)' || die "Release $helper_tag does not yet include the password command"
    fi
    printf '%s\n' "$bootstrap_password" | run_password_tool -set-admin-password
    unset bootstrap_password
    echo "Admin password reset. Sign in at /admin with the new password."
    if [ -n "$helper_dir" ]; then
        echo "On this older gateway, existing admin sessions remain valid until logout, expiry, or a gateway restart."
    fi
}
deploy_native() {
    [ "$(uname -s)" = Linux ] || die "Direct installation requires Linux"
    command -v setsid >/dev/null || die "Direct installation requires setsid"
    case "$(uname -m)" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; *) die "Unsupported CPU architecture";; esac
    source_db=
    if [ -n "$previous" ]; then
        version=$(cat "$previous/version")
        bind=$(cat "$previous/bind"); port=$(cat "$previous/port")
        if [ "$version" = "$tag" ]; then
            if ! native_pid "$previous" >/dev/null; then start_saved "$previous"; fi
            native_ready "$previous" "$bind" "$port" || die "Gateway not ready. See $previous/gateway.log"
            echo "$name already runs $tag at $(endpoint "$bind" "$port")."
            return
        fi
        [ "$(printf '%s\n%s\n' "$version" "$tag" | sort -V | tail -1)" = "$tag" ] || die "Refusing downgrade $version -> $tag"
        source_dir=$previous/data; source_db=$source_dir/fastgateway.db
    else
        bind=127.0.0.1; port=8989
        configure_address
        if [ -n "$source_dir" ]; then
            source_dir=$(cd "$source_dir" && pwd -P) || die "Missing data directory"
            case "${FASTGATEWAY_DB:-fastgateway.db}" in
                /*) source_db=$FASTGATEWAY_DB;;
                *) source_db="$source_dir/${FASTGATEWAY_DB:-fastgateway.db}";;
            esac
        fi
        ask_password "$source_dir"
    fi
    if [ -n "$source_db" ]; then [ -s "$source_db" ] || die "Missing source database: $source_db"; fi

    mkdir -p "$home_dir/releases"
    dir=$(mktemp -d "$home_dir/releases/$tag.XXXXXXXX")
    mkdir "$dir/data"
    download_linux_binary "$dir" "$arch" "$tag"
    printf '%s\n' native > "$dir/mode"
    printf '%s\n' "$tag" > "$dir/version"
    printf '%s\n' "$bind" > "$dir/bind"
    printf '%s\n' "$port" > "$dir/port"
    printf '%s\n' "$previous" > "$dir/previous"
    if [ -n "$previous" ]; then
        if [ -f "$previous/key-env" ]; then cp "$previous/key-env" "$dir/key-env"; fi
        if native_pid "$previous" >/dev/null; then touch "$dir/was-running"; fi
    elif [ -n "${FASTGATEWAY_MASTER_KEY:-}" ]; then
        printf '%s' "$FASTGATEWAY_MASTER_KEY" > "$dir/key-env"
    fi
    ln -s "$dir" "$home_dir/pending"
    trap finish_native EXIT
    trap 'exit 1' HUP INT TERM
    if [ -n "$previous" ]; then native_stop "$previous" || die "Could not stop the previous gateway"; fi
    if [ -n "$source_db" ]; then
        cp "$source_db" "$dir/data/fastgateway.db"
        for sidecar in -wal -shm -journal; do
            if [ -f "$source_db$sidecar" ]; then cp "$source_db$sidecar" "$dir/data/fastgateway.db$sidecar"; fi
        done
        key=$(dirname "$source_db")/master.key
        if [ -f "$key" ]; then cp "$key" "$dir/data/master.key"; fi
        if [ -f "$source_dir/config.yaml" ]; then cp "$source_dir/config.yaml" "$dir/data/config.yaml"; fi
    fi
    if [ -n "$source_db" ] || [ -n "$bootstrap_password" ]; then
        before=$(native_key_hash "$dir/data")
        native_start "$dir" 127.0.0.1 0 "$bootstrap_password" || die "Bootstrap or migration failed"
        bootstrap_password=
        native_stop "$dir" || die "Could not stop the migration check"
        if [ -n "$source_db" ]; then
            [ "$before" = "$(native_key_hash "$dir/data")" ] || die "Migration changed the master key"
        fi
    fi
    touch "$dir/public"
    start_saved "$dir" || die "Public listener failed to start"
    commit_current "$dir"
    echo "$name is healthy at http://$(endpoint "$bind" "$port")/admin ($tag). Log: $dir/gateway.log"
}

# Dispatch after reading the mode from the interrupted or active release.
pending=$(readlink "$home_dir/pending" || :)
previous=$(readlink "$home_dir/current" || :)
if [ "$action" = passwd ]; then change_password; exit 0; fi
saved=${pending:-$previous}
if [ -n "$saved" ]; then
    mode=docker
    if [ -f "$saved/mode" ]; then mode=$(cat "$saved/mode"); fi
    [ "${FASTGATEWAY_MODE:-$mode}" = "$mode" ] || die "This installation uses $mode"
else
    choose_mode
fi
case "$mode" in
    native) native_recover || die "Native recovery pending in $home_dir" ;;
    docker)
        command -v docker >/dev/null || die "Missing docker"
        docker info --format '{{.OSType}}' | grep -qx linux || die "A running Linux Docker engine is required"
        logging_driver=$(docker info --format '{{.LoggingDriver}}') || die "Cannot read the Docker logging driver"
        recover || die "Recovery incomplete. Keep $home_dir/pending and rerun after fixing the Docker error."
        ;;
    *) die "Unknown deployment mode: $mode" ;;
esac
previous=$(readlink "$home_dir/current" || :)
if [ -n "$previous" ]; then
    echo "Existing installation found. To reset its admin password, run sh deploy.sh passwd." >&2
fi
source_dir=${FASTGATEWAY_DATA_DIR:-}
if [ -z "$source_dir" ] && [ -s ./fastgateway.db ]; then source_dir=$PWD; fi
tag=${FASTGATEWAY_VERSION:-}
if [ -z "$tag" ]; then
    tag=$(latest_tag) || die "Cannot resolve the latest gateway release"
fi
printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' || die "Expected a stable release tag, got $tag"

if [ "$mode" = native ]; then
    deploy_native
    exit 0
fi

image="fastaigateway-local:$tag"
old=
if exists "$name"; then
    old=$(inspect "$name" '{{.Id}}')
elif [ -z "$previous" ] && [ -z "${FASTGATEWAY_CONTAINER:-}" ]; then
    # Recognize the earlier Compose installer by its release download URL.
    ids=$(docker ps -aq --filter label=com.docker.compose.service=gateway)
    for id in $ids; do
        case "$(inspect "$id" '{{json .Config.Cmd}}')" in *"$repo/releases/download/"*)
            [ -z "$old" ] || die "Multiple gateways found. Set FASTGATEWAY_CONTAINER."
            old=$id;;
        esac
    done
fi
version=
managed=false
if [ -n "$old" ]; then
    if [ "$(inspect "$old" '{{index .Config.Labels "io.fastgateway.deployer"}}')" = standalone ]; then
        managed=true
        version=$(inspect "$old" '{{index .Config.Labels "org.opencontainers.image.version"}}')
        active=$(generation "$old")
        [ "$active" = "$previous" ] || die "Expected FASTGATEWAY_HOME=${active%/releases/*} and its current link to $active"
    else
        version=$(inspect "$old" '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^FASTGATEWAY_VERSION=//p')
    fi
    if [ "$managed" = true ] && [ "$version" = "$tag" ]; then
        running "$old" || docker start "$old" >/dev/null
        healthy "$old" || die "$name at $version is not healthy. Inspect docker logs $name"
        echo "$name already runs $tag."
        exit 0
    fi
fi

port=${FASTGATEWAY_PORT:-8989}
internal=8989
bind=127.0.0.1
if [ -n "$old" ]; then
    old_name=$(inspect "$old" '{{.Name}}'); old_name=${old_name#/}
    # The dollar variables in these templates are expanded by docker inspect.
    # shellcheck disable=SC2016
    bindings=$(inspect "$old" '{{range $port, $items := .HostConfig.PortBindings}}{{range $items}}{{printf "%s|%s|%s\n" $port .HostIp .HostPort}}{{end}}{{end}}')
    printf '%s\n' "$bindings" | grep -Eq '^[0-9]+/tcp\|[a-fA-F0-9.:]*\|[0-9]+$' || die "Cannot identify the published TCP port on $old_name"
    [ "$(printf '%s\n' "$bindings" | wc -l)" -eq 1 ] || die "Multiple published ports on $old_name"
    internal=${bindings%%/*}; port=${bindings##*|}; address=${bindings#*|}; bind=${address%|*}; bind=${bind:-0.0.0.0}
fi
if [ -z "$previous" ]; then
    configure_address
    if [ -n "$old" ]; then ask_password "container $old_name"; else ask_password "$source_dir"; fi
fi

# A local version-tagged image can be reused after verifying its provenance labels.
if ! docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.source"}} {{index .Config.Labels "org.opencontainers.image.version"}}' "$image" 2>/dev/null | grep -Fxq "$repo $tag"; then
    echo "Packaging verified release $tag for this Docker engine..."
    docker build --build-arg "VERSION=$tag" -t "$image" - <<'DOCKERFILE'
FROM alpine:3.25
ARG VERSION
LABEL org.opencontainers.image.source="https://github.com/QuantaGenesis/FastAIGateway" org.opencontainers.image.version="${VERSION}"
RUN set -eu; case "$(uname -m)" in x86_64) arch=amd64;; aarch64) arch=arm64;; *) exit 1;; esac; \
    file="fastgateway-linux-$arch"; url="https://github.com/QuantaGenesis/FastAIGateway/releases/download/$VERSION"; \
    cd /tmp; wget -qO SHA256SUMS "$url/SHA256SUMS"; wget -qO "$file" "$url/$file"; \
    awk -v f="$file" '$2 == f {print; n++} END {exit n != 1}' SHA256SUMS > selected; sha256sum -c selected; \
    chmod 755 "$file"; mv "$file" /usr/local/bin/fastgateway; rm SHA256SUMS selected
WORKDIR /app
ENTRYPOINT ["/usr/local/bin/fastgateway"]
DOCKERFILE
fi

mkdir -p "$home_dir/releases"
dir=$(mktemp -d "$home_dir/releases/$tag.XXXXXXXX")
trial="$name-probe-${dir##*.}"
mkdir "$dir/data"
printf '%s\n' "$old" > "$dir/old-id"
printf '%s\n' "$trial" > "$dir/trial"
printf '%s\n' "$tag" > "$dir/version"
db=/app/fastgateway.db
config=/app/config.yaml
user=$(id -u):$(id -g)
network=bridge
: > "$dir/aliases"
pid=
offline_db=${FASTGATEWAY_DB:-}
: > "$dir/gateway.env"
if [ -n "$old" ]; then
    [ "$(inspect "$old" '{{.HostConfig.AutoRemove}}')" = false ] || die "$old_name uses --rm; stopping it would remove the rollback container"
    printf '%s\n' "$old_name" > "$dir/old-name"
    mount=$(inspect "$old" '{{range .Mounts}}{{if eq .Destination "/app"}}{{if eq .Type "bind"}}{{.Source}}{{else if eq .Type "volume"}}volume:{{.Name}}{{end}}{{end}}{{end}}')
    [ -n "$mount" ] || die "$old_name has no persistent /app mount"
    source_dir=$mount
    user=$(inspect "$old" '{{.Config.User}}'); user=${user:-0:0}
    network=$(inspect "$old" '{{.HostConfig.NetworkMode}}')
    if [ "$network" != default ] && [ "$network" != bridge ]; then
        # shellcheck disable=SC2016
        inspect "$old" '{{range $net := .NetworkSettings.Networks}}{{range $net.Aliases}}{{println .}}{{end}}{{end}}' > "$dir/aliases"
    fi
    # shellcheck disable=SC2016
    inspect "$old" '{{range .Config.Env}}{{$k := index (split . "=") 0}}{{if or (eq $k "FASTGATEWAY_ADMIN_PASSWORD") (eq $k "FASTGATEWAY_MASTER_KEY") (eq $k "FASTGATEWAY_DB")}}{{println .}}{{end}}{{end}}' > "$dir/container-env"
    if running "$old"; then
        touch "$dir/was-running"
        pid=$(gateway_pid "$old")
        case "$pid" in *[!0-9]*) die "Multiple gateway processes in $old_name";; esac
    fi
    if [ -n "$pid" ]; then
        touch "$dir/had-gateway"
        docker exec "$old" sh -ec 'tr "\000" "\n" < "/proc/$1/environ" | sed -n "/^FASTGATEWAY_[A-Z_]*=/p"' sh "$pid" > "$dir/container-env"
        cwd=$(docker exec "$old" readlink "/proc/$pid/cwd")
        docker exec "$old" cat "/proc/$pid/cmdline" > "$dir/args"
        cfg=$(tr '\000' '\n' < "$dir/args" | awk '/^--?config=/ {sub(/^--?config=/,""); print; exit} /^--?config$/ {getline; print; exit}')
        case "${cfg:-config.yaml}" in /*) config=$cfg;; *) config="$cwd/${cfg:-config.yaml}";; esac
        config=$(docker exec "$old" readlink -f "$config")
        db=$(docker exec "$old" sh -ec 'for f in /proc/"$1"/fd/*; do p=$(readlink "$f") || continue; case "$p" in *-wal) echo "${p%-wal}";; esac; done' sh "$pid")
        [ -n "$db" ] || die "Could not identify the live SQLite database of $old_name"
        if [ "$pid" != 1 ]; then
            mv "$dir/args" "$dir/manual-args"
            cp "$dir/container-env" "$dir/manual.env"
            printf '%s\n' "$cwd" > "$dir/old-cwd"
        else rm "$dir/args"; fi
        if [ -z "$version" ]; then
            version=$(docker exec "$old" "/proc/$pid/exe" -version 2>/dev/null) || version=
        fi
        if [ -z "$version" ]; then
            digest=$(docker exec "$old" sha256sum "/proc/$pid/exe"); digest=${digest%% *}
            version=$(version_for_digest "$digest")
        fi
    elif [ "$managed" = true ]; then
        db=$(cat "$previous/db"); config=$(cat "$previous/config")
    else
        offline_db=$(sed -n 's/^FASTGATEWAY_DB=//p' "$dir/container-env")
    fi
    sed -n '/^FASTGATEWAY_MASTER_KEY=/p; /^FASTGATEWAY_ADMIN_PASSWORD=/p' "$dir/container-env" > "$dir/gateway.env"
    rm "$dir/container-env"
elif [ -n "$previous" ]; then
    source_dir=$previous/data
    db=$(cat "$previous/db"); config=$(cat "$previous/config")
    user=$(cat "$previous/user"); port=$(cat "$previous/port"); internal=$(cat "$previous/internal-port")
    bind=$(cat "$previous/bind")
    network=$(cat "$previous/network"); cp "$previous/aliases" "$dir/aliases"
    cp "$previous/gateway.env" "$dir/gateway.env"
    version=$(cat "$previous/version")
else
    if [ -z "$source_dir" ]; then
        user=$(docker run --rm --network none --mount "type=bind,src=$dir/data,dst=/app" --entrypoint stat "$image" -c %u:%g /app)
    fi
    if [ -n "${FASTGATEWAY_MASTER_KEY:-}" ]; then printf 'FASTGATEWAY_MASTER_KEY=%s\n' "$FASTGATEWAY_MASTER_KEY" > "$dir/gateway.env"; fi
fi
if [ -n "$source_dir" ]; then
    if [ -n "$old" ]; then
        set -- --volumes-from "$old:ro"; source_mount=/app
    else
        source_dir=$(cd "$source_dir" && pwd -P) || die "Missing source directory"
        set -- --mount "type=bind,src=$source_dir,dst=/source,readonly"; source_mount=/source
    fi
    if [ -z "$pid" ] && [ -z "$previous" ]; then
        if [ -z "$version" ]; then
            digest=$(docker run --rm --network none "$@" --entrypoint sh "$image" -ec '
                if [ -f "$1/fastgateway" ]; then sha256sum "$1/fastgateway"; fi' sh "$source_mount")
            if [ -n "$digest" ]; then version=$(version_for_digest "${digest%% *}"); else version="existing database"; fi
        fi
        # An offline import has no file descriptors. Read the same YAML field
        # as the application, including quoted paths, nested dirs and comments.
        if [ -z "$offline_db" ]; then
            offline_db=$(docker run --rm "$@" --entrypoint sh "$image" -ec '
                cd "$1"
                if [ -s config.yaml ]; then
                    apk add --no-cache yq-go >&2
                    yq -r ".db_path // \"fastgateway.db\"" config.yaml
                else echo fastgateway.db; fi' sh "$source_mount")
        fi
        case "$offline_db" in /*) db=$offline_db;; *) db="/app/$offline_db";; esac
        if [ -z "$old" ]; then
            user=$(docker run --rm --network none "$@" --entrypoint stat "$image" -c %u:%g "$source_mount/${db#/app/}")
        fi
    fi
fi
printf '%s\n' docker > "$dir/mode"
case "$db" in /app/*) ;; *) die "Database outside /app: $db";; esac
case "$config" in /app/*) ;; *) die "Config outside /app: $config";; esac
case "$db$config" in *'/../'*|*'
'*) die "Unexpected state path";; esac
case "$port" in ''|*[!0-9]*) die "Invalid port $port";; esac
if [ -n "$version" ] && printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
    newest=$(printf '%s\n%s\n' "$tag" "$version" | sort -V | tail -1)
    [ "$newest" = "$tag" ] || die "Refusing downgrade $version -> $tag. Restore the matching backup for a downgrade."
fi
if [ -n "$source_dir" ]; then
    docker run --rm --network none "$@" --mount "type=bind,src=$dir/data,dst=/copy" --entrypoint sh "$image" -ec '
        cd "$1"; db=${2#/app/}; test -s "$db" || { echo "Missing database: $db" >&2; exit 1; }
        bytes=0
        for f in "$db" "$db-wal" "$db-shm" "$db-journal"; do
            if [ -f "$f" ]; then bytes=$((bytes + $(stat -c %s "./$f"))); fi
        done
        free=$(df -Pk /copy | awk "END {print \$4}")
        [ "$free" -gt "$((bytes / 1024))" ] || { echo "Insufficient space for the database copy" >&2; exit 1; }
    ' sh "$source_mount" "$db"
fi
printf '%s\n' "$db" > "$dir/db"
printf '%s\n' "$config" > "$dir/config"
printf '%s\n' "$user" > "$dir/user"
printf '%s\n' "$port" > "$dir/port"
printf '%s\n' "$bind" > "$dir/bind"
printf '%s\n' "$internal" > "$dir/internal-port"
printf '%s\n' "$network" > "$dir/network"
echo "Deploying ${version:-first deployment} -> $tag. Data destination: $dir/data"

# From here on, any interrupted operation has enough metadata for recovery.
ln -s "$dir" "$home_dir/pending"
on_exit() {
    rc=$?
    trap - EXIT HUP INT TERM
    if ! recover; then echo "Recovery pending in $home_dir. Rerun deploy.sh." >&2; exit 1; fi
    exit "$rc"
}
trap on_exit EXIT
trap 'exit 1' HUP INT TERM
if [ -n "$old" ]; then
    stop_timeout=45
    if [ -f "$dir/manual-args" ]; then
        if ! docker exec "$old" sh -ec 'kill -TERM "$1"; n=0; while kill -0 "$1" 2>/dev/null; do n=$((n+1)); [ "$n" -le 45 ]; sleep 1; done' sh "$pid"; then
            if running "$old"; then die "Could not drain the previous gateway"; fi
        fi
        # The gateway has flushed. An idle Alpine PID 1 shell may ignore TERM.
        stop_timeout=3
    fi
    docker stop -t "$stop_timeout" "$old" >/dev/null
    if [ "$pid" = 1 ] && [ "$(inspect "$old" '{{.State.ExitCode}}')" != 0 ]; then
        die "Previous gateway exited with an error during shutdown"
    fi
fi

if [ -n "$source_dir" ]; then
    docker run --rm --network none --entrypoint sh "$@" \
        --mount "type=bind,src=$dir/data,dst=/copy" "$image" -ec '
        db=${1#/app/}; cfg=${2#/app/}; cd "$3"
        [ -s "$db" ] || { echo "Missing existing database $db" >&2; exit 1; }
        chown "$(stat -c %u:%g .)" /copy
        chmod "$(stat -c %a .)" /copy
        for path in "$db" "$db-wal" "$db-shm" "$db-journal" "$(dirname "$db")/master.key" "$cfg"; do
            [ -e "$path" ] || continue
            [ -f "$path" ] || exit 1
            parent=$(dirname "$path")
            mkdir -p "/copy/$parent"
            cp -p "./$path" "/copy/$path"
            chown "$(stat -c %u:%g "$parent")" "/copy/$parent"
            chmod "$(stat -c %a "$parent")" "/copy/$parent"
        done' sh "$db" "$config" "$source_mount"
    echo "Original data retained at $source_dir"
fi

start_gateway() {
    instance=$1; shift
    case "$logging_driver" in
        json-file|local) set -- --log-driver "$logging_driver" --log-opt max-size=5m --log-opt max-file=2 "$@";;
    esac
    docker run -d --name "$instance" "$@" --user "$user" --workdir /app \
        --label io.fastgateway.deployer=standalone --label "io.fastgateway.generation=$dir" \
        --mount "type=bind,src=$dir/data,dst=/app" --env-file "$dir/gateway.env" \
        -e "FASTGATEWAY_LISTEN=:$internal" -e "FASTGATEWAY_DB=$db" \
        --stop-timeout 45 --health-cmd "wget -qO /dev/null http://127.0.0.1:$internal/admin" \
        --health-interval 10s --health-timeout 3s --health-retries 3 --health-start-period "${wait_seconds}s" \
        "$image" -config "$config"
}

if [ -n "$source_dir" ] || [ -n "$bootstrap_password" ]; then
    key_hash() {
        docker run --rm --network none --entrypoint sh --mount "type=bind,src=$dir/data,dst=/state,readonly" "$image" -ec '
            key="/state/$(dirname "${1#/app/}")/master.key"
            if [ -f "$key" ]; then sha256sum < "$key"; else echo external; fi' sh "$db"
    }
    if [ -n "$source_dir" ]; then before=$(key_hash); fi
    if [ -n "$bootstrap_password" ]; then
        FASTGATEWAY_ADMIN_PASSWORD=$bootstrap_password start_gateway "$trial" --network none -e FASTGATEWAY_ADMIN_PASSWORD >/dev/null
        unset FASTGATEWAY_ADMIN_PASSWORD
        bootstrap_password=
    else
        start_gateway "$trial" --network none >/dev/null
    fi
    if ! healthy "$trial"; then
        docker logs --tail 200 "$trial" 2>&1 | tail -c 65536 > "$dir/probe.log"
        die "Migration or private health check failed. See $dir/probe.log"
    fi
    docker stop -t 45 "$trial" >/dev/null
    docker rm "$trial" >/dev/null
    if [ -n "$source_dir" ]; then
        after=$(key_hash)
        [ "$before" = "$after" ] || die "Migration changed the master key. Check the source key."
    fi
fi
if [ -n "$old" ] && [ "$old_name" = "$name" ]; then docker rename "$old" "$trial-old"; fi
case "$bind" in *:*) bind="[$bind]";; esac
set -- --network "$network"
while IFS= read -r alias; do
    if [ -n "$alias" ]; then set -- "$@" --network-alias "$alias"; fi
done < "$dir/aliases"
start_gateway "$name" "$@" -p "$bind:$port:$internal" --restart unless-stopped >/dev/null
healthy "$name" || die "New container failed its health check. Data retained in $dir"
commit_current "$dir"
echo "$name is healthy at http://$bind:$port/admin ($tag). Active data: $home_dir/current/data"
