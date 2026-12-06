import os

from fastapi import FastAPI

app = FastAPI()


@app.get("/")
def index():
    return {"instance": os.environ["HOLT_INSTANCE"], "database_url": os.environ["DATABASE_URL"]}
