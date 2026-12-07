# SERVICE_IMAGE 指向已经包含业务程序、Ubuntu 24.04 系统 Python 和 nsjail 的镜像。
ARG SERVICE_IMAGE
FROM ubuntu:24.04 AS python-packages
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates python3-venv \
    && rm -rf /var/lib/apt/lists/*
COPY requirements.txt /tmp/requirements.txt
RUN /usr/bin/python3 -m venv /tmp/build-venv \
    && /tmp/build-venv/bin/python -m pip install \
       --no-cache-dir --no-compile --only-binary=:all: \
       --target /opt/sandbox-python -r /tmp/requirements.txt

FROM ${SERVICE_IMAGE}
COPY --from=python-packages /opt/sandbox-python/ /opt/sandbox-python/
