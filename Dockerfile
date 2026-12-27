# Production image, for Cloud Run. See docs/deploy.md.
# Templates, styles and migrations are built into the binary.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /server ./cmd/server

# Distroless: no shell or package manager, just CA certificates for TLS to
# the database and the email provider.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /server /server
USER nonroot
# Makes Go free memory sooner when it gets near Cloud Run's 512 MiB.
ENV GOMEMLIMIT=400MiB
ENTRYPOINT ["/server"]
