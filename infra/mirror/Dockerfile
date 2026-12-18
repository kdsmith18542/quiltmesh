# Built FROM scratch around a static binary: nothing is pulled.
FROM scratch
COPY qm-mirror /qm-mirror
USER 990:979
ENTRYPOINT ["/qm-mirror"]
