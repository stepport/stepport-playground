#!/bin/sh
set -eu
umask 077

invalid() {
    echo "Invalid Redis fixture settings. Use a lowercase run UUID and distinct 32-64 character lowercase hex passwords." >&2
    exit 1
}

if [ -n "${PLAYGROUND_REPORT_REDIS_RUN_ID:-}" ]; then
    [ -z "${PLAYGROUND_REDIS_RUN_ID:-}" ] || invalid
    run=$PLAYGROUND_REPORT_REDIS_RUN_ID
    writer=$PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD
    reader=$PLAYGROUND_REPORT_REDIS_READER_PASSWORD
    fixture=$PLAYGROUND_REPORT_REDIS_FIXTURE_PASSWORD
    role=report
    namespace=reports
    read_extra=" +getrange"
    fixture_extra=" +rpush"
else
    run=$PLAYGROUND_REDIS_RUN_ID
    writer=$PLAYGROUND_REDIS_WRITER_PASSWORD
    reader=$PLAYGROUND_REDIS_READER_PASSWORD
    fixture=$PLAYGROUND_REDIS_FIXTURE_PASSWORD
    role=payment
    namespace=idempotency
    read_extra=""
    fixture_extra=""
fi

# Only a literal UUID can be interpolated into an ACL key pattern.
[ "${#run}" -eq 36 ] && printf '%s' "$run" | grep -Eq '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' || invalid
for password in "$writer" "$reader" "$fixture"; do
    case "$password" in *[!0-9a-f]*) invalid ;; esac
    [ "${#password}" -ge 32 ] && [ "${#password}" -le 64 ] || invalid
done
[ "$writer" != "$reader" ] && [ "$writer" != "$fixture" ] && [ "$reader" != "$fixture" ] || invalid

digest() {
    printf '%s' "$1" | sha256sum | cut -d' ' -f1
}

scope="~playground:$run:$namespace:*"
cat > /data/users.acl <<ACL
user default off
user ${role}_writer on #$(digest "$writer") %W$scope +set
user ${role}_reader on #$(digest "$reader") %R$scope +get +pexpiretime +time +multi +exec$read_extra
user fixture on #$(digest "$fixture") ~playground:*:$namespace:* +get +set +pexpireat +ping$fixture_extra
ACL
unset PLAYGROUND_REDIS_WRITER_PASSWORD PLAYGROUND_REDIS_READER_PASSWORD PLAYGROUND_REDIS_FIXTURE_PASSWORD
unset PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD PLAYGROUND_REPORT_REDIS_READER_PASSWORD PLAYGROUND_REPORT_REDIS_FIXTURE_PASSWORD
exec redis-server --aclfile /data/users.acl --save "" --appendonly no
