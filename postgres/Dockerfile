FROM postgres:17.12-alpine@sha256:69bacad2d537e24ac7f3e54cf875c3f0c2e8a985a40db3f63d27ab777748cd67
# The entrypoint runs SQL as postgres even when the checkout is owner-only.
COPY --chmod=0444 init.sql /docker-entrypoint-initdb.d/01-payments.sql
