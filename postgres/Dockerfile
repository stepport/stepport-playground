FROM postgres:19.0-alpine@sha256:6b82e2d3451fb17269ec8993e3aaad8e02f8d729c8c207a0a3cb83a3e938b6b8
# The entrypoint runs SQL as postgres even when the checkout is owner-only.
COPY --chmod=0444 init.sql /docker-entrypoint-initdb.d/01-payments.sql
