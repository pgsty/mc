FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build

LABEL maintainer="pgsty <https://github.com/pgsty/mc>"

ENV GOPATH /go
ENV CGO_ENABLED 0

WORKDIR /src

RUN apk add -U --no-cache ca-certificates && \
    mkdir -p /scratch-root/tmp /scratch-root/.mc && \
    chmod 1777 /scratch-root/tmp /scratch-root/.mc

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Development image by default. Formal releases use .github/goreleaser.yml;
# without caller-supplied LDFLAGS this image reports DEVELOPMENT.GOGET metadata.
ARG LDFLAGS=""
RUN go build -trimpath -tags kqueue \
    -ldflags "${LDFLAGS}" \
    -o /go/bin/mc .

FROM scratch

# Scratch has no passwd database or getent. Keep the default /.mc writable
# for numeric users even when the runtime leaves HOME unset.
ENV HOME=/

COPY --from=build /scratch-root/ /

COPY --from=build /go/bin/mc /usr/bin/mc
COPY --from=build /src/CREDITS /licenses/CREDITS
COPY --from=build /src/LICENSE /licenses/LICENSE
COPY --from=build /src/NOTICE /licenses/NOTICE
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

ENTRYPOINT ["mc"]
