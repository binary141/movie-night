FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Shown in the page footer. Declared after go mod download so changing it
# doesn't download dependencies again.
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${VERSION}" -o /movie-night .

FROM alpine:latest
RUN adduser -D app
USER app
COPY --from=build /movie-night /usr/local/bin/movie-night
EXPOSE 3411
CMD ["movie-night"]
