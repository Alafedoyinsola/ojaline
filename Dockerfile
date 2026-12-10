# Build a static OjaLine binary, then ship it on a minimal base image.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web/ ./web/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /ojaline .

FROM gcr.io/distroless/static-debian12
COPY --from=build /ojaline /ojaline
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/ojaline"]
