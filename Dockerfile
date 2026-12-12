# syntax=docker/dockerfile:1

FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/sovgate ./cmd/sovgate \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mockllm ./cmd/mockllm

# The mock server gets its own small image for compose and the chaos tests.
FROM gcr.io/distroless/static-debian12:nonroot AS mockllm
COPY --from=build /out/mockllm /mockllm
EXPOSE 9000
ENTRYPOINT ["/mockllm"]

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/sovgate /sovgate
EXPOSE 8080 8081
USER nonroot:nonroot
ENTRYPOINT ["/sovgate"]
