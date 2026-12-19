# syntax=docker/dockerfile:1
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/company-kb ./cmd/company-kb

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/company-kb /company-kb
USER 65532:65532
ENTRYPOINT ["/company-kb"]
