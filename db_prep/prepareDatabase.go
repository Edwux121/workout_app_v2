// Script that can be used to convert https://github.com/RepDB/exercise-dataset to Postgres DB
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/jmoiron/sqlx"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
)

var schema = `
DROP TABLE IF EXISTS logs, workout_junction, workouts, exercises, exercises_categories, users CASCADE;

CREATE TABLE users (
    id SERIAL PRIMARY KEY,
    username VARCHAR(50) UNIQUE NOT NULL,
    password_hash TEXT NOT NULL
);

CREATE TABLE exercises_categories (
    id SERIAL PRIMARY KEY,
    exercise_type TEXT UNIQUE NOT NULL
);

CREATE TABLE exercises (
    id SERIAL PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT,
    category_id INT NOT NULL REFERENCES exercises_categories(id),
    equipment TEXT,
    primary_muscles TEXT[],
    secondary_muscles TEXT[],
    image_start_url TEXT,
    image_peak_url TEXT
);

CREATE TABLE workouts (
    id SERIAL PRIMARY KEY,
    user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    workout_name TEXT NOT NULL
);

CREATE TABLE workout_junction (
    id SERIAL PRIMARY KEY,
    workout_id INT NOT NULL REFERENCES workouts(id) ON DELETE CASCADE,
    exercise_id INT NOT NULL REFERENCES exercises(id) ON DELETE CASCADE
);

CREATE TABLE logs (
    id SERIAL PRIMARY KEY,
    junction_id INT NOT NULL REFERENCES workout_junction(id) ON DELETE CASCADE,
    set_number INT NOT NULL,
    weight DOUBLE PRECISION,
    reps INT,
    time_recorded TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
`

const (
	exercisesFile = "exercises.json"
	imagesDir     = "images/flat"
)

// Accessing nested information in json
type ExerciseWrapper struct {
	Exercises []Exercise `json:"exercises"`
}

type Exercise struct {
	Name             string         `json:"name_en"`
	Description      string         `json:"description_en"`
	Category         string         `json:"category"`
	Equipment        string         `json:"equipment"`
	PrimaryMuscles   []string       `json:"primary_muscles"`
	SecondaryMuscles []string       `json:"secondary_muscles"`
	Images           ExerciseImages `json:"images"`
}

type ExerciseImages struct {
	Flat FlatImages `json:"flat"`
}

type FlatImages struct {
	Main  *string `json:"main"`
	Start *string `json:"start"`
	Peak  *string `json:"peak"`
}

// Config holds every setting the script reads from .env
type Config struct {
	PsqlHost     string
	PsqlPort     string
	PsqlUser     string
	PsqlPassword string
	PsqlDBName   string
	S3Endpoint   string
	S3AccessKey  string
	S3SecretKey  string
	S3Region     string
	S3Bucket     string
}

func main() {
	verbose := flag.Bool("verbose", false, "enable per-item debug logging")
	flag.Parse()

	logLevel := slog.LevelInfo
	if *verbose {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})))

	// All the real work happens in run(), so every error ends up here in one place
	if err := run(); err != nil {
		slog.Error("Database preparation failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	if err := godotenv.Load(); err != nil {
		return fmt.Errorf("load .env file: %w", err)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	data, err := readExercises(exercisesFile)
	if err != nil {
		return err
	}

	db, err := connectToDb(cfg)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer db.Close()

	s3Client, err := setupS3Client(ctx, cfg)
	if err != nil {
		return err
	}
	if err := prepareS3(ctx, s3Client, cfg.S3Bucket); err != nil {
		return err
	}
	return prepareDatabase(db, data, cfg)
}

// loadConfig reads all required environment variables and reports every missing one at once
func loadConfig() (Config, error) {
	var missing []string
	get := func(key string) string {
		value := os.Getenv(key)
		if value == "" {
			missing = append(missing, key)
		}
		return value
	}

	cfg := Config{
		PsqlHost:     get("PSQL_HOST"),
		PsqlPort:     get("PSQL_PORT"),
		PsqlUser:     get("PSQL_USER"),
		PsqlPassword: get("PSQL_PASSWORD"),
		PsqlDBName:   get("PSQL_DB_NAME"),
		S3Endpoint:   get("S3_ENDPOINT"),
		S3AccessKey:  get("S3_ACCESS_KEY"),
		S3SecretKey:  get("S3_SECRET_KEY"),
		S3Region:     get("S3_REGION"),
		S3Bucket:     get("S3_BUCKET_NAME"),
	}

	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing environment variables: %v", missing)
	}
	return cfg, nil
}

func readExercises(path string) (ExerciseWrapper, error) {
	var data ExerciseWrapper

	file, err := os.Open(path)
	if err != nil {
		return data, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()

	if err := json.NewDecoder(file).Decode(&data); err != nil {
		return data, fmt.Errorf("decode %s: %w", path, err)
	}
	return data, nil
}

func connectToDb(cfg Config) (*sqlx.DB, error) {
	psqlInfo := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		cfg.PsqlHost, cfg.PsqlPort, cfg.PsqlUser, cfg.PsqlPassword, cfg.PsqlDBName)

	// SQLX opens and pings the DB
	return sqlx.Connect("postgres", psqlInfo)
}

func prepareDatabase(db *sqlx.DB, data ExerciseWrapper, cfg Config) error {
	start := time.Now()
	categories := []string{"strength", "cardio", "stretching", "plyometrics", "olympic"}
	categoryIDs := map[string]int{}
	inserted := 0

	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}

	tx, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	slog.Info("Uploading decoded exercises to postgres", "count", len(data.Exercises))

	// Insert each category and ask Postgres which id it assigned
	for _, category := range categories {
		var id int
		if err := tx.Get(&id, "INSERT INTO exercises_categories (exercise_type) VALUES ($1) RETURNING id", category); err != nil {
			return fmt.Errorf("insert category %q: %w", category, err)
		}
		categoryIDs[category] = id
	}

	for _, ex := range data.Exercises {
		categoryID, ok := categoryIDs[ex.Category]
		if !ok {
			slog.Warn("Skipping exercise with unknown category", "category", ex.Category, "exercise", ex.Name)
			continue
		}

		// Some exercises have only one image (90-90-hold-main.webp),
		// others have two (90-90-switch-start.webp and 90-90-switch-peak.webp)
		var startImg, peakImg *string
		if ex.Images.Flat.Main != nil {
			startImg = buildImageURL(cfg.S3Endpoint, cfg.S3Bucket, ex.Images.Flat.Main)
		} else {
			startImg = buildImageURL(cfg.S3Endpoint, cfg.S3Bucket, ex.Images.Flat.Start)
			peakImg = buildImageURL(cfg.S3Endpoint, cfg.S3Bucket, ex.Images.Flat.Peak)
		}

		// Store an empty array instead of NULL when there are no secondary muscles
		secondaryMuscles := ex.SecondaryMuscles
		if secondaryMuscles == nil {
			secondaryMuscles = []string{}
		}

		_, err := tx.Exec(
			`INSERT INTO exercises (name, description, category_id, equipment, primary_muscles, secondary_muscles, image_start_url, image_peak_url)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			ex.Name, ex.Description, categoryID, ex.Equipment, ex.PrimaryMuscles, secondaryMuscles, startImg, peakImg)
		if err != nil {
			return fmt.Errorf("insert exercise %q: %w", ex.Name, err)
		}

		inserted++
		slog.Debug("Staged exercise", "name", ex.Name, "category_id", categoryID)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	slog.Info("Postgres seeding complete",
		"inserted", inserted,
		"skipped", len(data.Exercises)-inserted,
		"duration", time.Since(start).Round(time.Millisecond),
	)
	return nil
}

func buildImageURL(endpoint, bucket string, path *string) *string {
	if path == nil {
		return nil
	}
	fullURL := fmt.Sprintf("%s/%s/%s", endpoint, bucket, *path)
	return &fullURL
}

func setupS3Client(ctx context.Context, cfg Config) (*s3.Client, error) {
	creds := credentials.NewStaticCredentialsProvider(cfg.S3AccessKey, cfg.S3SecretKey, "")

	awsCfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion(cfg.S3Region),
		config.WithCredentialsProvider(creds),
	)
	if err != nil {
		return nil, fmt.Errorf("load S3 SDK config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(cfg.S3Endpoint)
		o.UsePathStyle = true
	})
	return client, nil
}

func prepareS3(ctx context.Context, client *s3.Client, bucketName string) error {
	start := time.Now()

	if err := createBucket(ctx, client, bucketName); err != nil {
		return err
	}

	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		return fmt.Errorf("read images directory: %w", err)
	}

	uploaded, failed := 0, 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		imgPath := imagesDir + "/" + entry.Name()
		if err := uploadFile(ctx, client, bucketName, imgPath); err != nil {
			slog.Error("Could not upload image", "file", imgPath, "error", err)
			failed++
			continue
		}

		uploaded++
		slog.Debug("Uploaded exercise image", "name", entry.Name())
	}

	slog.Info("S3 seeding complete",
		"uploaded", uploaded,
		"failed", failed,
		"duration", time.Since(start).Round(time.Millisecond))
	return nil
}

func createBucket(ctx context.Context, client *s3.Client, bucketName string) error {
	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(bucketName),
	})

	var alreadyOwned *types.BucketAlreadyOwnedByYou
	var alreadyExists *types.BucketAlreadyExists
	switch {
	case err == nil:
		slog.Info("Bucket created successfully", "name", bucketName)
	case errors.As(err, &alreadyOwned), errors.As(err, &alreadyExists):
		slog.Info("Bucket already exists, reusing it", "name", bucketName)
	default:
		return fmt.Errorf("create S3 bucket %q: %w", bucketName, err)
	}
	return nil
}

func uploadFile(ctx context.Context, client *s3.Client, bucketName, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(path),
		Body:   file,
	})
	return err
}
