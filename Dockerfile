FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=0.1.0
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /searchhub ./cmd/searchhub && mkdir /datadir

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /searchhub /searchhub
COPY --from=build --chown=65532:65532 /datadir /data
ENV SEARCHHUB_LISTEN=0.0.0.0:8790 SEARCHHUB_DATA_DIR=/data
VOLUME /data
EXPOSE 8790
ENTRYPOINT ["/searchhub", "serve"]
