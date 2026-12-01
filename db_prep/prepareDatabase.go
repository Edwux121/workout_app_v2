// Script that can be used to convert https://github.com/RepDB/exercise-dataset to Postgres DB
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"encoding/json"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jmoiron/sqlx"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
)

var schema = `
CREATE TABLE users (
    id SERIAL PRIMARY KEY,
    username VARCHAR(50) UNIQUE NOT NULL,
    password_hash TEXT NOT NULL
);

CREATE TABLE exercises_categories (
    id SERIAL PRIMARY KEY,
    exercise_type TEXT NOT NULL
);

CREATE TABLE exercises (
    id SERIAL PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT,
    category_id INT REFERENCES exercises_categories(id),
    equipment TEXT,
    primary_muscle TEXT,
    secondary_muscles TEXT[], 
    image_start_url TEXT,
    image_peak_url TEXT
);

CREATE TABLE workouts (
    id SERIAL PRIMARY KEY,
    user_id INT REFERENCES users(id) ON DELETE CASCADE,
    workout_name TEXT NOT NULL
);

CREATE TABLE workout_junction (
    id SERIAL PRIMARY KEY,
    workout_id INT REFERENCES workouts(id) ON DELETE CASCADE,
    exercise_id INT REFERENCES exercises(id) ON DELETE CASCADE
);

CREATE TABLE logs (
    id SERIAL PRIMARY KEY,
    junction_id INT REFERENCES workout_junction(id) ON DELETE CASCADE,
    set_number INT NOT NULL,
    weight DOUBLE PRECISION,
    reps INT,
    time_recorded TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
`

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
	Images           ExerciseImages `json:"images""`
}

type ExerciseImages struct {
	Flat FlatImages `json:"flat"`
}

type FlatImages struct {
	Main  *string `json:"main"`
	Start *string `json:"start"`
	Peak  *string `json:"peak"`
}

func main() {

	file, err := os.Open("exercises.json")
	if err != nil {
		log.Fatalf("Failed to open file: %v", err)
	}
	defer file.Close()

	err = godotenv.Load()

	if err != nil {
		log.Fatal("Error loading .env file")
	}

	host := os.Getenv("PSQL_HOST")
	port := os.Getenv("PSQL_PORT")
	user := os.Getenv("PSQL_USER")
	password := os.Getenv("PSQL_PASSWORD")
	dbname := os.Getenv("PSQL_DB_NAME")

	db, err := connectToDb(host, port, user, password, dbname)

	if err != nil {
		log.Fatal(err)
	}

	var data ExerciseWrapper

	decoder := json.NewDecoder(file)
	err = decoder.Decode(&data)

	if err != nil {
		log.Fatalf("Failed to decode JSON: %v", err)
	}

	s3Client := setupS3Client()
	prepareS3(s3Client)
	prepareDatabase(db, data)

	defer db.Close()
}

func connectToDb(host string, port string, user string, password string, dbname string) (*sqlx.DB, error) {
	psqlInfo := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		host, port, user, password, dbname)

	// SQLX opens and pings the DB
	db, err := sqlx.Connect("postgres", psqlInfo)
	if err != nil {
		return nil, err
	}

	return db, nil
}

func prepareDatabase(db *sqlx.DB, data ExerciseWrapper) {
	s3Endpoint := os.Getenv("S3_ENDPOINT")
	s3Bucket := os.Getenv("S3_BUCKET_NAME")
	categoryIDs := map[string]int{
		"strength":    1,
		"cardio":      2,
		"stretching":  3,
		"plyometrics": 4,
		"olympic":     5,
	}

	db.MustExec(schema)

	tx := db.MustBegin()
	if len(data.Exercises) > 0 {
		fmt.Printf("Successfully loaded %d exercises.\n", len(data.Exercises))
		fmt.Println("Uploading decoded data to Postgres")

		tx.MustExec("INSERT INTO exercises_categories (exercise_type) VALUES ($1), ($2), ($3), ($4), ($5)", "strength", "cardio", "stretching", "plyometrics", "olympic")

		for i := 0; i < len(data.Exercises); i++ {
			var startImg, peakImg *string
			secondaryMuscles := data.Exercises[i].SecondaryMuscles

			// For each exercise check the images urls, if secondaryMuscles is present, what id to add for exercise category
			// Some exercises might have only one image 90-90-hold-main.webp
			// And some might have two 90-90-switch-peak.webp and 90-90-switch-start.webp
			if data.Exercises[i].Images.Flat.Main != nil {
				startImg = buildImageURL(s3Endpoint, s3Bucket, data.Exercises[i].Images.Flat.Main)
				peakImg = nil
			} else {
				startImg = buildImageURL(s3Endpoint, s3Bucket, data.Exercises[i].Images.Flat.Start)
				peakImg = buildImageURL(s3Endpoint, s3Bucket, data.Exercises[i].Images.Flat.Peak)
			}
			if secondaryMuscles == nil {
				secondaryMuscles = []string{}
			}
			categoryID, ok := categoryIDs[data.Exercises[i].Category]
			if !ok {
				fmt.Printf("Unknown category %q for exercise %q", data.Exercises[i].Category, data.Exercises[i].Name)
			}
			tx.MustExec("INSERT INTO exercises (name, description, category_id, equipment, primary_muscle, secondary_muscles, image_start_url, image_peak_url) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", data.Exercises[i].Name, data.Exercises[i].Description, categoryID, data.Exercises[i].Equipment, data.Exercises[i].PrimaryMuscles, secondaryMuscles, startImg, peakImg)
		}
	}
	tx.Commit()
	fmt.Printf("Successfully uploaded %d exercises.\n", len(data.Exercises))
}

func buildImageURL(endpoint, bucket string, path *string) *string {
	if path == nil {
		return nil
	}
	fullURL := fmt.Sprintf("%s/%s/%s", endpoint, bucket, *path)
	return &fullURL
}

func setupS3Client() *s3.Client {
	endpoint := os.Getenv("S3_ENDPOINT")
	accessKey := os.Getenv("S3_ACCESS_KEY")
	secretKey := os.Getenv("S3_SECRET_KEY")
	region := os.Getenv("S3_REGION")

	creds := credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")

	cfg, err := config.LoadDefaultConfig(context.TODO(),
		config.WithRegion(region),
		config.WithCredentialsProvider(creds),
	)

	if err != nil {
		log.Fatalf("Unable to load SDK config, %v", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})

	return client

}

func prepareS3(client *s3.Client) {
	bucketName := os.Getenv("S3_BUCKET_NAME")
	_, err := client.CreateBucket(context.TODO(), &s3.CreateBucketInput{
		Bucket: aws.String(bucketName),
	})

	if err != nil {
		fmt.Printf("Bucket creation note: %v\n", err)
	} else {
		fmt.Println("Bucket created successfully!")

		entries, err := os.ReadDir("images/flat")

		if err != nil {
			fmt.Printf("Could not read images directory: %v", err)
		} else {
			count := 0
			fileNames := []string{}
			for _, entry := range entries {
				if !entry.IsDir() {
					fileNames = slices.Insert(fileNames, count, entry.Name())
					count++
				}
			}
			for i := 0; i < count; i++ {
				imgPath := "images/flat/" + fileNames[i]
				file, err := os.Open(imgPath)

				if err != nil {
					fmt.Printf("Couldn't open file %v to upload. Error: %v\n", fileNames[i], err)
				} else {
					defer file.Close()
					_, err := client.PutObject(context.TODO(), &s3.PutObjectInput{
						Bucket: aws.String(bucketName),
						Key:    aws.String(imgPath),
						Body:   file,
					})
					if err != nil {
						fmt.Printf("Could not upload the file: %v", err)
					} else {
						err = s3.NewObjectExistsWaiter(client).Wait(
							context.TODO(), &s3.HeadObjectInput{Bucket: aws.String(bucketName), Key: aws.String(imgPath)}, time.Minute)
						if err != nil {
							fmt.Printf("Failed attempt to wait for object %s to exists. \n", imgPath)
						} else {
							fmt.Printf("Successfully uploaded %s to %s bucket. \n", imgPath, bucketName)
						}
					}
				}
			}
		}
	}

}
