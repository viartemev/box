# Codex в песочнице box, вход через подписку ChatGPT.
# auth.json собирается при старте из заглушки access-токена и id-токена без подписи;
# refresh-токен остаётся на хосте, обновляет его box.
ARG BASE=box-base:latest
FROM ${BASE}

ARG CODEX_VERSION=0.169.0
# --ignore-scripts: зависимости без lock-файла не исполняют код при установке. Codex он не нужен:
# бинарник приходит готовым в пакете платформы (optionalDependencies), install-скриптов нет.
RUN npm install -g --no-fund --no-audit --ignore-scripts "@openai/codex@${CODEX_VERSION}" \
 && npm cache clean --force

COPY --chown=agent:agent config.toml /home/agent/.codex/config.toml
COPY codex-auth.sh /etc/box/entry.d/codex-auth.sh

ENV CODEX_HOME=/home/agent/.codex
