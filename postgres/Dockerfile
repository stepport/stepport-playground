FROM postgres:19.0-alpine@sha256:5ff02674c0b20dbb699e58729e56619dec69c9f3f691f303b629c0326f552c89
# The entrypoint runs SQL as postgres even when the checkout is owner-only.
COPY --chmod=0444 init.sql /docker-entrypoint-initdb.d/01-payments.sql
