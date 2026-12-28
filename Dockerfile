FROM golang:1.27-alpine AS build

WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN mkdir -p /out && CGO_ENABLED=0 go build -trimpath -o /out/localchain .

FROM alpine:3.22

WORKDIR /app
COPY --from=build /out/localchain /app/localchain
COPY render-start.sh /app/render-start.sh

ENV DATA_DIR=/var/data
EXPOSE 8080
CMD ["sh", "/app/render-start.sh"]
