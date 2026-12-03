FROM pgsty/silo@sha256:c20d112390b9a9ce8c11b8af95ad35bcaa62f4759663c09c936cd8d2b511f329 AS silo
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/niche/*.go ./cmd/niche/
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/niche ./cmd/niche
RUN install -d -m 0711 /out/data && install -d -m 0700 /out/data/silo /out/data/.niche /out/run

FROM scratch

COPY --from=silo /usr/bin/silo /usr/local/bin/silo
COPY --from=silo /licenses/LICENSE /licenses/NOTICE /licenses/CREDITS /usr/share/doc/silo/
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/niche /usr/local/bin/niche
COPY --from=build --chown=10001:10001 /out/data/ /data/
COPY --from=build --chown=10001:10001 /out/run/ /run/niche/

ENV HOME=/run/niche PATH=/usr/local/bin
USER 0:0
EXPOSE 9000
HEALTHCHECK --interval=10s --timeout=3s --start-period=60s \
    CMD ["/usr/local/bin/niche", "healthcheck", "--quiet"]
ENTRYPOINT ["/usr/local/bin/niche"]
CMD ["serve"]
