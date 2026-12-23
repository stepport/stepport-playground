FROM redis:8.12.2-alpine@sha256:7c001f908c1ff6b7cb87fabf75dce17abea4de0f4a4a1e26d94a43a7c2a4ddb2
COPY --chmod=0555 start.sh /usr/local/bin/start-fixture
USER redis
ENTRYPOINT ["/usr/local/bin/start-fixture"]
