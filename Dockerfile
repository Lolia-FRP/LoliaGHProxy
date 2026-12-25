FROM --platform=$BUILDPLATFORM golang:1-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /loliaghproxy . \
    && mkdir -p -m 0700 /cache/loliaghproxy

FROM scratch
COPY LICENSE /usr/share/licenses/loliaghproxy/LICENSE
COPY --from=build /loliaghproxy /loliaghproxy
COPY --from=build --chown=10001:10001 /cache/ /var/cache/
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY config.example.yaml /etc/loliaghproxy/config.yaml
USER 10001:10001
VOLUME ["/var/cache/loliaghproxy"]
EXPOSE 8080
ENTRYPOINT ["/loliaghproxy"]
CMD ["-config", "/etc/loliaghproxy/config.yaml"]
