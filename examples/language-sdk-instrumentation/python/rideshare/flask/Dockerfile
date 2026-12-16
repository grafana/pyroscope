# Build the dependencies against the same Python the distroless runtime ships
# (debian12 -> 3.11), so the compiled wheels load there unchanged.
FROM python:3.11-slim AS build

COPY requirements.txt .
RUN pip install --no-cache-dir --target=/packages -r requirements.txt

FROM gcr.io/distroless/python3-debian12

WORKDIR /app
COPY --from=build /packages /packages
COPY lib ./lib

ENV PYTHONPATH=/packages
ENV PYTHONUNBUFFERED=1
CMD ["lib/server.py"]
