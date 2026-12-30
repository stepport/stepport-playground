FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY main.go store.go ./
RUN --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -o /s3fixture .

FROM scratch
COPY --from=build /s3fixture /s3fixture
USER 65532:65532
EXPOSE 9000
HEALTHCHECK --interval=2s --timeout=2s --retries=10 CMD ["/s3fixture", "-healthcheck"]
ENTRYPOINT ["/s3fixture"]
