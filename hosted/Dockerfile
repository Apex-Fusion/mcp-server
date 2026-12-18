FROM golang:1.26.10-alpine AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY contract/ ./contract/
COPY internal/ ./internal/
RUN go build -mod=readonly -trimpath -ldflags="-s -w" -o /vector-mcp ./cmd/vector-mcp

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /vector-mcp /vector-mcp
ENV VECTOR_OGMIOS_WS_POOL_SIZE=16
USER 65532:65532
EXPOSE 3000
ENTRYPOINT ["/vector-mcp"]
