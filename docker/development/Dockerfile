FROM golang:1.27-alpine

RUN apk --no-cache add \
    bash \
    git \
    g++ \
    openssl

# Mock creator for `make mocks` and `make go-generate`. The committed mocks
# come from this version. v2.20.0 panics on the Go 1.26 standard library.
ARG MOCKERY_VERSION="2.53.8"
# The checksums are those of the release archives. A changed archive fails the build.
ARG MOCKERY_SHA256_X86_64="6d697a28d39ed2af55f3a80c6136babbe84e272849f377d8e2dde14c56e18f3d"
ARG MOCKERY_SHA256_ARM64="c5e6bb68b91506d558a5f92e819585714fdebb914b0262a420c935f356e513cc"
RUN case "$(uname -m)" in \
      x86_64) arch=x86_64; sum="${MOCKERY_SHA256_X86_64}" ;; \
      aarch64|arm64) arch=arm64; sum="${MOCKERY_SHA256_ARM64}" ;; \
      *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;; \
    esac && \
    wget -q -O /tmp/mockery.tar.gz "https://github.com/vektra/mockery/releases/download/v${MOCKERY_VERSION}/mockery_${MOCKERY_VERSION}_Linux_${arch}.tar.gz" && \
    echo "${sum}  /tmp/mockery.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/mockery.tar.gz -C /go/bin/ mockery && \
    rm /tmp/mockery.tar.gz

# Create user
ARG uid=1000
ARG gid=1000
RUN if ! getent passwd "$uid" > /dev/null 2>&1; then \
      addgroup -g "$gid" rf && \
      adduser -D -u "$uid" -G rf rf; \
    fi && \
    chown -R "$uid":"$gid" /go

USER $uid
WORKDIR /go/src/github.com/saremox/redis-operator
