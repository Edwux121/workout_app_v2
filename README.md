# workout_app_v2
Workout app written in Go

# SQL schema
![alt text](schema.png)

# Database preparation
Before running the script login to your postgres database and execute these two commands:
1. Create a new user with a password `CREATE USER workout_app_user WITH PASSWORD 'your_secure_password';`
2. Create the database and assign ownership to the new user `CREATE DATABASE workout_app_db OWNER workout_app_user;`

## Running the script
1. Download the [RepDB exercise dataset](https://github.com/RepDB/exercise-dataset) and put `exercises.json` and the `images/` folder inside `db_prep/` (both are git-ignored)
2. Copy the env template and fill in your values: `cp db_prep/.env.template db_prep/.env`
   - `PSQL_HOST`, `PSQL_PORT`, `PSQL_USER`, `PSQL_PASSWORD`, `PSQL_DB_NAME` - your Postgres connection
   - `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_REGION`, `S3_BUCKET_NAME` - your local S3 (S3Proxy)
3. Make sure Postgres and S3Proxy are running
4. Run the script from inside `db_prep/` (it uses relative paths):
   ```sh
   cd db_prep
   go run .            # normal output
   go run . -verbose   # also logs every exercise and image
   ```

> ⚠️ The script **drops and recreates all tables** on every run, so any data in them is lost.
