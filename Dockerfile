FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
ENV GOTOOLCHAIN=auto
RUN CGO_ENABLED=0 go build -v -o agent-api .

# 第二阶段：运行
FROM alpine:3.21
RUN adduser -D -u 10001 app && mkdir -p /app && chown app:app /app
COPY --from=build /src/agent-api /agent-api
USER app
WORKDIR /app
HEALTHCHECK CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null 2>&1 || exit 1
CMD ["/agent-api"]
