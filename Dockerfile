FROM pgsty/silo@sha256:c20d112390b9a9ce8c11b8af95ad35bcaa62f4759663c09c936cd8d2b511f329 AS silo
FROM --platform=$BUILDPLATFORM golang:1.26.10-trixie@sha256:fd9a91f0ece5664556f4851d06dce5e5b505a71166dffd385a03ba9d200b6983 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/niche/*.go ./cmd/niche/
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/niche ./cmd/niche
RUN install -d -m 0700 /out/data /out/run

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

COPY --from=silo /usr/bin/silo /usr/local/bin/silo
COPY --from=silo /licenses/LICENSE /licenses/NOTICE /licenses/CREDITS /usr/share/doc/silo/
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/niche /usr/local/bin/niche
COPY --from=build --chown=10001:10001 /out/data/ /data/
COPY --from=build --chown=10001:10001 /out/run/ /run/niche/

ENV HOME=/run/niche
USER 10001:10001
EXPOSE 9000
HEALTHCHECK --interval=10s --timeout=3s --start-period=60s CMD ["niche", "status", "--quiet"]
ENTRYPOINT ["niche"]
CMD ["serve"]
