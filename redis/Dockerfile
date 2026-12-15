FROM redis:7.4.12-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe
COPY --chmod=0555 start.sh /usr/local/bin/start-fixture
USER redis
ENTRYPOINT ["/usr/local/bin/start-fixture"]
