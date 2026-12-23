# syntax=docker/dockerfile:1
FROM golang:1.26.12-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/meridianciscomdt ./cmd/meridianciscomdt

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/meridianciscomdt /meridianciscomdt
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/meridianciscomdt"]
CMD ["-config", "/etc/meridianciscomdt/config.yaml"]
