FROM golang:1.26-alpine AS builder

RUN apk add --no-cache gcc musl-dev

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=1 GOOS=linux go build -trimpath -ldflags="-s -w -linkmode external -extldflags '-static'" -o /out/monomail-sync .

FROM almalinux:9

RUN dnf install -y epel-release \
 && dnf --enablerepo=crb install -y imapsync ca-certificates curl \
 && dnf clean all \
 && rm -rf /var/cache/dnf \
 && useradd -r -s /usr/sbin/nologin -d /var/lib/monomail-sync monomail-sync \
 && install -d -m 0750 -o monomail-sync -g monomail-sync /var/lib/monomail-sync /var/lib/monomail-sync/LOG_imapsync /var/lib/monomail-sync/logs

COPY --from=builder /out/monomail-sync /usr/local/bin/monomail-sync

USER monomail-sync
WORKDIR /var/lib/monomail-sync
ENV HOME=/var/lib/monomail-sync

EXPOSE 8000

ENTRYPOINT ["/usr/local/bin/monomail-sync"]
