FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /bridge .

FROM python:3.14-slim
RUN apt-get update && apt-get install -y --no-install-recommends iputils-ping \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir tplink-deco-api==2.2.0
COPY --from=build /bridge /usr/local/bin/bridge
COPY poller.py /app/poller.py
VOLUME /data
CMD ["bridge"]
