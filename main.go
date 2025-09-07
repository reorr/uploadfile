package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"fundamental/pkg/middlewares"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/oklog/ulid/v2"
	"github.com/rs/zerolog/log"
)

func main() {

	// The HTTP Server
	server := &http.Server{Addr: "0.0.0.0:8080", Handler: service()}

	// Server run context
	serverCtx, serverStopCtx := context.WithCancel(context.Background())

	// Listen for syscall signals for process to interrupt/quit
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		<-sig

		// Shutdown signal with grace period of 30 seconds
		shutdownCtx, cancel := context.WithTimeout(serverCtx, 30*time.Second)
		defer cancel()

		go func() {
			<-shutdownCtx.Done()
			if shutdownCtx.Err() == context.DeadlineExceeded {
				log.Fatal().Msg("graceful shutdown timed out.. forcing exit.")
			}
		}()

		// Trigger graceful shutdown
		err := server.Shutdown(shutdownCtx)
		if err != nil {
			log.Fatal().Err(err).Msg("server shutdown failed")
		}
		serverStopCtx()
	}()

	// Run the server
	log.Info().Msg("Listening on :8080")
	err := server.ListenAndServe()
	if err != nil && err != http.ErrServerClosed {
		log.Fatal().Err(err).Msg("server failed")
	}

	// Wait for server context to be stopped
	<-serverCtx.Done()
}

func service() http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middlewares.LoggerMiddleware)

	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("sup"))
	})

	r.Post("/binary-upload", handleBinaryUpload)
	r.Post("/test-binary-upload", handleTestUploadBinary)
	r.Post("/form-data-upload", handleFormDataUpload)

	r.Get("/slow", func(w http.ResponseWriter, r *http.Request) {
		// Simulates some hard work.
		//
		// We want this handler to complete successfully during a shutdown signal,
		// so consider the work here as some background routine to fetch a long running
		// search query to find as many results as possible, but, instead we cut it short
		// and respond with what we have so far. How a shutdown is handled is entirely
		// up to the developer, as some code blocks are preemptible, and others are not.
		time.Sleep(5 * time.Second)

		w.Write([]byte(fmt.Sprintf("all done.\n")))
	})

	return r
}

func handleBinaryUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	defer r.Body.Close() // It's good practice to close the request body.
	checksum := r.Header.Get("X-Checksum")

	hash := md5.New()
	tee := io.TeeReader(r.Body, hash)

	hashVal := hex.EncodeToString(hash.Sum(nil))

	if checksum != hashVal {
		log.Error().
			Str("expected", checksum).
			Str("actual", hashVal).
			Msg("checksum mismatch")
		writeMessage(w, http.StatusBadRequest, "checksum mismatch")
		return
	}

	filename, err := saveToTempFile(tee)
	if err != nil {
		// Check if the error is due to the request body being too large.
		if isEntityTooLarge(err, w) {
			return
		}
		// Any other error is a server-side issue.
		log.Error().
			Err(err).Msg("can not save file")
		writeMessage(w, http.StatusInternalServerError, "can not save file")
		return
	}
	defer os.Remove(filename)

	writeMessage(w, http.StatusNoContent, "file uploaded")
}

func handleTestUploadBinary(w http.ResponseWriter, r *http.Request) {
	f, err := os.Open("/home/kodokhujan/Pictures/1678023051553.jpg")
	if err != nil {
		log.Error().
			Err(err).
			Str("file", f.Name()).
			Msg("can not open file")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer f.Close()

	hash := md5.New()
	tee := io.TeeReader(f, hash)
	hashVal := hex.EncodeToString(hash.Sum(nil))

	req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/binary-upload", tee)
	if err != nil {
		log.Error().
			Err(err).
			Str("file", f.Name()).
			Msg("can not create request")
		writeMessage(w, http.StatusInternalServerError, "can not create request")
		return
	}

	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("X-Checksum", hashVal)
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		log.Error().
			Err(err).
			Msg("can not send request")
		writeMessage(w, http.StatusInternalServerError, "can not send request")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		log.Debug().
			Str("file", f.Name()).
			Int("status_code", resp.StatusCode).
			Msg("file upload failed")
		writeMessage(w, http.StatusInternalServerError, "file upload failed")
		return
	}

	writeMessage(w, http.StatusNoContent, "file uploaded")
}

func handleFormDataUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20) // 10 MB total request limit
	err := r.ParseMultipartForm(5 << 20)            // 5 MB max memory for file parts
	if err != nil {
		// Check if the error is due to the request body being too large.
		if isEntityTooLarge(err, w) {
			return
		}
		// Otherwise, it's a general parsing error.
		log.Error().Err(err).Msg("can not parse multipart form")
		writeMessage(w, http.StatusBadRequest, "can not parse multipart form")
		return
	}
	defer r.MultipartForm.RemoveAll()

	file, _, err := r.FormFile("file")
	if err != nil {
		log.Error().
			Err(err).
			Msg("can not get form file")
		writeMessage(w, http.StatusBadRequest, "can not get form file")
		return
	}
	defer file.Close()

	filename, err := saveToTempFile(file)
	if err != nil {
		log.Error().
			Err(err).
			Msg("can not save file")

		writeMessage(w, http.StatusInternalServerError, "can not save file")
		return
	}
	defer os.Remove(filename)

	writeMessage(w, http.StatusNoContent, "file uploaded")
}

func saveToTempFile(file io.Reader) (string, error) {
	f, err := os.OpenFile(filepath.Join("/tmp", ulid.Make().String()), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", err
	}
	defer f.Close()

	d, err := io.Copy(f, file)
	if err != nil {
		return "", err
	}

	log.Info().
		Int64("written_size", d).
		Str("stored_file", f.Name()).
		Msg("file uploaded")

	return f.Name(), nil
}

func isEntityTooLarge(err error, w http.ResponseWriter) bool {
	if _, ok := err.(*http.MaxBytesError); ok {
		writeMessage(w, http.StatusRequestEntityTooLarge, "request body too large")
		return true
	}
	return false
}

func writeMessage(w http.ResponseWriter, status int, msg string) {
	var j struct {
		Msg string `json:"message"`
	}

	j.Msg = msg

	w.Header().Add("content-type", "application/json")
	w.WriteHeader(status)

	json.NewEncoder(w).Encode(j)
}
