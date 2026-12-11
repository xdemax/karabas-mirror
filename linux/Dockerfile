FROM python:3.12-alpine

WORKDIR /app
COPY mirror.py /app/mirror.py

RUN adduser -D -H -h /data karabas \
    && mkdir -p /data \
    && chown karabas:karabas /data

USER karabas
VOLUME ["/data"]
EXPOSE 8095

HEALTHCHECK --interval=60s --timeout=5s --start-period=30s \
    CMD wget -qO- http://127.0.0.1:8095/healthz >/dev/null || exit 1

ENTRYPOINT ["python3", "/app/mirror.py"]
CMD ["serve", "--data-dir", "/data", "--bind", "0.0.0.0", "--port", "8095", \
     "--sync-every", "600"]
