FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /holub ./cmd/holub

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /holub /usr/local/bin/holub
ENTRYPOINT ["holub"]
CMD ["serve"]
