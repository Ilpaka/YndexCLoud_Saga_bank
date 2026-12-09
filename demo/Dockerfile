FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /service .
FROM scratch
COPY --from=build /service /service
USER 65532:65532
ENTRYPOINT ["/service"]
