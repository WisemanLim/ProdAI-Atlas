# atlas-manager — go-gin (multi-stage: dev = local 모드, runtime = prod 모드)
FROM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS dev
WORKDIR /src
ENV GOFLAGS=-mod=mod
COPY go.mod go.sum* ./
RUN go mod download || true
COPY . .
RUN go mod tidy
EXPOSE 8080
CMD ["sh", "-c", "go mod tidy && go run ./cmd/server"]

# go.mod·go.sum 그대로 빌드 — dev 의 go mod tidy 를 거치지 않는다
FROM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG VERSION=0.0.0-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/server ./cmd/server

# make db-* 타겟이 컨테이너 셸을 쓰므로 distroless 대신 alpine (정적 바이너리)
FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2 AS runtime
RUN adduser -D -u 65532 app && mkdir -p /app/data && chown app /app/data
COPY --from=build /out/server /server
USER 65532
EXPOSE 8080
ENTRYPOINT ["/server"]
