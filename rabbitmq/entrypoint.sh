#!/bin/sh
set -eu
umask 077
# Allow only independently generated hex values into the template. No
# credentials in the image, process arguments or startup diagnostics.
awk '
function fail() { print "Invalid RabbitMQ fixture configuration" > "/dev/stderr"; exit 1 }
BEGIN {
    id = ENVIRON["PLAYGROUND_RABBITMQ_RUN_ID"]
    ref = ENVIRON["PLAYGROUND_RABBITMQ_REFERENCE"]
    if (length(id) != 32 || id ~ /[^0-9a-f]/ || (ref != "on" && ref != "off")) fail()
    split("APP COMMAND DEAD PROVISIONER OBSERVER REFERENCE", roles, " ")
    for (i in roles) {
        role = roles[i]
        password = ENVIRON["PLAYGROUND_RABBITMQ_" role "_PASSWORD"]
        if (length(password) != 64 || password ~ /[^0-9a-f]/ || seen[password]++) fail()
        secrets[role] = password
    }
}
ref == "off" && /"destination"[[:space:]]*:[[:space:]]*"payment\.reference"/ { next }
{
    gsub(/@RUN@/, id)
    for (role in secrets) gsub("@" role "@", secrets[role])
    print
}
' /definitions.json > /var/lib/rabbitmq/definitions.json
exec docker-entrypoint.sh rabbitmq-server
