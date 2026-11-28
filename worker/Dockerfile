# Dixie worker: the Python-only work (local embeddings and reranking now; document parsing, OCR, transcription,
# families and sky checks as they move off the main app). Build from the repo root:
#   docker compose build worker
FROM python:3.12.3-slim

ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 PIP_NO_CACHE_DIR=1 PIP_DISABLE_PIP_VERSION_CHECK=1
# onnxruntime / ctranslate2 need libgomp; PyMuPDF and opencv-headless need nothing extra
RUN apt-get update && apt-get install -y --no-install-recommends libgomp1 && rm -rf /var/lib/apt/lists/*

WORKDIR /opt/dixie
COPY worker/requirements.lock.txt /tmp/requirements.lock.txt
RUN pip install -r /tmp/requirements.lock.txt

# Code last, so dependency layers stay cached across code changes
COPY pyproject.toml README.md ./
COPY dixie ./dixie
COPY migrations ./migrations
COPY profiles ./profiles
COPY integrations ./integrations
COPY webassets ./webassets
RUN pip install --no-deps -e .

# Runs as the host user (compose sets user:), with HOME set to the host home so ~/.cache/dixie and the
# workspace paths stored in the database resolve the same inside and outside the container.
EXPOSE 8770
CMD ["python", "-m", "dixie.worker_api"]
