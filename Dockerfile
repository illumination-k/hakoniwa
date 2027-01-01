# syntax=docker/dockerfile:1
FROM golang:1.27.5-bookworm AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/hakoniwa ./cmd/hakoniwa

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/hakoniwa /hakoniwa
ENTRYPOINT ["/hakoniwa"]
