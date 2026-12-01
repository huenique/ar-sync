# arsync-relay: static binary, no shell, no OS packages. Build the binary first
# (deploy.sh does), then: docker build -t rtsync-relay:<ver> .
FROM scratch
COPY --chmod=0755 arsync-relay /arsync-relay
USER 65532:65532
EXPOSE 47900
ENTRYPOINT ["/arsync-relay", "-listen", "0.0.0.0:47900", "-data", "/data", "-config", "/config/stores.json"]
