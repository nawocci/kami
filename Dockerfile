# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/kami .

FROM alpine:3.22
RUN addgroup -S kami && adduser -S -G kami kami
COPY --from=build /out/kami /usr/local/bin/kami
RUN mkdir -p /data && chown kami:kami /data

USER kami
VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/kami"]
CMD ["-addr", ":8080", "-data", "/data"]
