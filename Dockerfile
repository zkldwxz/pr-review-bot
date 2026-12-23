FROM python:3.12-slim

RUN useradd -u 10001 -m -s /usr/sbin/nologin bot \
    && mkdir -p /app /data \
    && chown bot:bot /data

WORKDIR /app
COPY --chown=bot:bot bot.py /app/bot.py

USER bot
ENV PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1 \
    STATE_PATH=/data/state.json

ENTRYPOINT ["python3", "/app/bot.py"]
