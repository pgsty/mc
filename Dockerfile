FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build

LABEL maintainer="pgsty <https://github.com/pgsty/mc>"

ENV GOPATH /go
ENV CGO_ENABLED 0

WORKDIR /src

RUN apk add -U --no-cache ca-certificates && mkdir -p /scratch-root/tmp && chmod 1777 /scratch-root/tmp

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

COPY --from=build /scratch-root/ /

COPY --from=build /go/bin/mc /usr/bin/mc
COPY --from=build /src/CREDITS /licenses/CREDITS
COPY --from=build /src/LICENSE /licenses/LICENSE
COPY --from=build /src/NOTICE /licenses/NOTICE
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

ENTRYPOINT ["mc"]
