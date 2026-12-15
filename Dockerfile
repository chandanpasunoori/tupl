# Builds the tupl server as a static binary on a minimal image.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tupl ./cmd/tupl

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /tupl /tupl
EXPOSE 8080 9090
ENTRYPOINT ["/tupl", "serve"]
