# docker build -t jira-tracker --build-arg VERSION=0.1.0 .
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api ./api
COPY *.go ./
ARG VERSION=dev
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /jira-tracker .

# The program, the certificate authorities it checks Jira with, and nothing else.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /jira-tracker /jira-tracker
EXPOSE 50051
USER 65532:65532
ENTRYPOINT ["/jira-tracker"]
