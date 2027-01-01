# Builds the operator. Works for linux/amd64 and linux/arm64:
#   docker buildx build --platform linux/amd64,linux/arm64 -t <image> .
# The image also carries /helper, a small program the operator runs in the
# short-lived pods of its phases (see internal/helper).
# TARGET selects another main package (the end-to-end test builds its fakes
# with it).
# The patch version is pinned: a cached golang:1.27 can lack security fixes.
FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
ARG TARGETOS
ARG TARGETARCH
ARG TARGET=./cmd/manager
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api api
COPY cmd cmd
COPY internal internal
COPY phase phase
COPY test test
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/app ${TARGET} && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/helper ./cmd/helper

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/app /app
COPY --from=build /out/helper /helper
USER 65532:65532
ENTRYPOINT ["/app"]
