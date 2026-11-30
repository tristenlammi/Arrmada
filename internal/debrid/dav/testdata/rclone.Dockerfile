# Arrmada's test image plus rclone and FUSE, for the opt-in rclone and live TorBox tests in this
# package (never CI). Build: docker build -t arrmada-tests-rclone:local -f internal/debrid/dav/testdata/rclone.Dockerfile .
FROM rclone/rclone:1.68.2 AS rclone
FROM arrmada-tests-goffmpeg:1.26.9
RUN apt-get update && apt-get install -y --no-install-recommends fuse3 && rm -rf /var/lib/apt/lists/* \
 && echo user_allow_other >> /etc/fuse.conf
COPY --from=rclone /usr/local/bin/rclone /usr/local/bin/rclone
