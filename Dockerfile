FROM golang:1.27.5-alpine3.24 AS build
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /my-mail .

FROM alpine:3.24
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 service
COPY --from=build /my-mail /my-mail
USER 10001
# The container has 256 MB. Go gives memory back before this, and the rest is
# for what it does not count: 159 MiB at most in all on Linux, measured by
# TestMemory with six emails of 25 MB leaving.
ENV PORT=8080 GOMEMLIMIT=140MiB
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=20s CMD wget -qO /dev/null http://127.0.0.1:8080/healthz
ENTRYPOINT ["/my-mail"]
