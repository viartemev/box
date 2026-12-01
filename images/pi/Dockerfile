# pi в песочнице box с подпиской Claude: токен в ANTHROPIC_OAUTH_TOKEN (заглушка вида
# sk-ant-oat01-<заглушка>), auth.json нет — pi нечего обновлять внутри VM. Свои провайдеры
# (models.json) кладёт хук box-files из agents.pi.files (box pi import).
ARG BASE=box-base:latest
FROM ${BASE}

ARG PI_VERSION=1.5.2
# --ignore-scripts: зависимости без lock-файла не исполняют код при установке. В дереве pi 1.5.2
# install-скрипты только у protobufjs (предупреждение о версиях) и @google/genai (пустой):
# нативные модули pi-tui приходят готовыми сборками (prebuilds).
RUN npm install -g --no-fund --no-audit --ignore-scripts "@earendil-works/pi-coding-agent@${PI_VERSION}" \
 && npm cache clean --force

# fd — поиск файлов pi (@ в запросе). Без него pi пытается скачать fd, а с PI_OFFLINE только
# предупреждает «fd not found». В Debian бинарник называется fdfind.
RUN apt-get update \
 && apt-get install -y --no-install-recommends fd-find \
 && ln -s /usr/bin/fdfind /usr/local/bin/fd \
 && rm -rf /var/lib/apt/lists/*

COPY --chown=agent:agent settings.json /home/agent/.pi/agent/settings.json

# Без проверки версий, каталога моделей и телеметрии установки.
ENV PI_CODING_AGENT_DIR=/home/agent/.pi/agent \
    PI_OFFLINE=1 \
    PI_TELEMETRY=0
