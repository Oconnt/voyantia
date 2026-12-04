FROM golang:1.26.10-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY model ./model
COPY gateway ./gateway
COPY orchestration ./orchestration
COPY skills ./skills
COPY state ./state
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/aiops ./cmd/aiops

FROM debian:bookworm-slim
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/aiops /usr/local/bin/aiops
RUN install -d -o 65532 -g 65532 -m 0700 /var/lib/voyantia /workspace /workspace/run
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/aiops"]
CMD ["-serve", "/etc/voyantia/services.json"]
