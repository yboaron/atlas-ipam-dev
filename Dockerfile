FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/ipam-server ./cmd/ipam-server

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/ipam-server /ipam-server
USER 65532:65532
EXPOSE 9500
VOLUME ["/data"]
ENTRYPOINT ["/ipam-server"]
CMD ["-listen", ":9500", "-db", "/data/ipam.db"]
