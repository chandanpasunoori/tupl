# Builds the zbar server as a static binary on a minimal image.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /zbar ./cmd/zbar

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /zbar /zbar
EXPOSE 8080 9090
ENTRYPOINT ["/zbar", "serve"]
