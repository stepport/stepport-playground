#!/bin/sh
set -eu
# A TCP listener alone cannot establish routing readiness.
nc -z localhost 5672
rabbitmqctl --quiet list_bindings -p "run-$PLAYGROUND_RABBITMQ_RUN_ID" source_name destination_name routing_key |
awk '
$1 == "payment.events" && $2 == "payment.reference" && $3 == "payment.authorized.v1" { events++ }
$1 == "payment.commands" && $2 == "payment.refunds" && $3 == "payment.refund.v1" { commands++ }
$1 == "payment.commands" && $2 == "payment.command.reference" && $3 == "stock.reserve.v1" { stock++ }
$1 == "payment.dead" && $2 == "payment.refunds.dead" && $3 == "payment.refund.rejected.v1" { dead++ }
END { exit !(commands == 1 && stock == 1 && dead == 1 && events + 0 == (ENVIRON["PLAYGROUND_RABBITMQ_REFERENCE"] == "on")) }
'
