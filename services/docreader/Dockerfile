FROM python:3.12-slim@sha256:d348349087e79cfc52b4a3eda389c62ff9cee8f71f01cafb9e0f4e3e7eb70c14
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
# Optional build-time RapidOCR ONNX engine (Apache-2.0). Default stays slim
# with Apache-2.0 Tesseract 5 + chi_sim/eng baked offline into the image.
ARG INSTALL_RAPIDOCR=0
LABEL org.opencontainers.image.title="rag-platform-docreader" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.source="https://github.com/hzc19970630/rag-platform"

# B42 offline CPU OCR: Apache-2.0 Tesseract 5 with baked Chinese + English
# traineddata so pure-intranet deployments never download weights at runtime.
RUN apt-get update -qq \
    && apt-get install -y --no-install-recommends \
        tesseract-ocr \
        tesseract-ocr-eng \
        tesseract-ocr-chi-sim \
    && rm -rf /var/lib/apt/lists/*

RUN useradd --create-home --uid 10001 docreader
WORKDIR /app
COPY services/docreader/main.py services/docreader/requirements.txt ./
COPY services/docreader/docreader_pkg ./docreader_pkg
COPY contracts/proto/docreader/v1/docreader.proto /tmp/docreader.proto
ARG PIP_INDEX_URL=https://pypi.org/simple
RUN pip install --no-cache-dir --index-url "${PIP_INDEX_URL}" --timeout 60 --retries 3 -r requirements.txt \
    && if [ "${INSTALL_RAPIDOCR}" = "1" ]; then \
        pip install --no-cache-dir --index-url "${PIP_INDEX_URL}" --timeout 120 --retries 3 rapidocr-onnxruntime==1.4.4 \
        && pip uninstall -y opencv-python \
        && pip install --no-cache-dir --index-url "${PIP_INDEX_URL}" --timeout 120 --retries 3 opencv-python-headless; \
    fi \
    && mkdir -p /app/generated \
    && python -m grpc_tools.protoc -I/tmp --python_out=/app/generated --grpc_python_out=/app/generated /tmp/docreader.proto \
    && touch /app/generated/__init__.py
USER docreader
EXPOSE 50051 8080
CMD ["python", "main.py"]
