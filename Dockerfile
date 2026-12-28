FROM golang:1.26.12-alpine3.25@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS source
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=secret,id=go_proxy_ca,target=/etc/ssl/certs/go-proxy-ca.crt go mod download
COPY cmd ./cmd
COPY internal ./internal

FROM source AS vet
RUN go vet ./...

FROM source AS test
RUN go test -count=1 ./...

FROM source AS build
RUN go build -mod=readonly -trimpath -o /payments ./cmd/payments

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
COPY --from=build /payments /usr/local/bin/payments
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/payments"]
