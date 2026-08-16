# syntax=docker/dockerfile:1

# ---- build stage -----------------------------------------------------
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY badumsh.go .
# CGO disabled -> fully static binary, no libc dependency issues moving
# into the alpine (musl) runtime image below.
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/badumsh badumsh.go

# ---- runtime stage -----------------------------------------------------
FROM alpine:3.20

# openssh-client: the backup itself shells out to `ssh`.
# tzdata: lets CRON_SCHEDULE be interpreted in a timezone other than UTC.
# ca-certificates: needed for the ntfy.sh HTTPS notification calls.
RUN apk add --no-cache openssh-client tzdata ca-certificates

COPY --from=build /out/badumsh /usr/local/bin/badumsh
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh /usr/local/bin/badumsh

# Defaults - override any of these with `docker run -e ...`.
ENV CONFIG_PATH=/config/config.yml \
    CRON_SCHEDULE="*/15 * * * *" \
    RUN_ON_START=true \
    TZ=UTC

# /config: mount your config.yml (and SSH key/known_hosts under /root/.ssh)
# /backups: mount the local path backups should land in (must match
#           `destination:` in your config.yml)
VOLUME ["/config", "/backups"]

ENTRYPOINT ["/entrypoint.sh"]