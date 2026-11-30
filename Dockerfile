FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /satya-bot .

# distroless/static ships CA certificates (needed for api.telegram.org) and
# runs as a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /satya-bot /satya-bot
ENTRYPOINT ["/satya-bot"]
