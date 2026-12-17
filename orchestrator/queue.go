package function

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	taskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"google.golang.org/api/idtoken"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	ctClient     *cloudtasks.Client
	ctClientOnce sync.Once
)

func getCloudTasksClient(ctx context.Context) (*cloudtasks.Client, error) {
	var initErr error
	ctClientOnce.Do(func() {
		ctClient, initErr = cloudtasks.NewClient(ctx)
	})
	return ctClient, initErr
}

// enqueueTask creates a Cloud Tasks HTTP task targeting the Cloud Run service.
// The task name is derived from the jobID to provide deduplication — if GitHub
// retries a webhook, the same task name prevents double-enqueue.
func enqueueTask(ctx context.Context, path string, payload []byte, jobID int64) error {
	// Task IDs may only contain letters, numbers, hyphens, underscores.
	// Convert path like "/task/queued" → "queued" for the suffix.
	pathSuffix := path[strings.LastIndex(path, "/")+1:]
	return scheduleTask(ctx, path, payload, fmt.Sprintf("job-%d-%s", jobID, pathSuffix), time.Now())
}

// scheduleTask creates the named task, delivered no earlier than at.
func scheduleTask(ctx context.Context, path string, payload []byte, name string, at time.Time) error {
	client, err := getCloudTasksClient(ctx)
	if err != nil {
		return fmt.Errorf("create cloud tasks client: %w", err)
	}

	queuePath := os.Getenv("CLOUD_TASKS_QUEUE")
	if queuePath == "" {
		return fmt.Errorf("CLOUD_TASKS_QUEUE environment variable not set")
	}

	cloudRunURL := os.Getenv("CLOUD_RUN_URL")
	if cloudRunURL == "" {
		return fmt.Errorf("CLOUD_RUN_URL environment variable not set")
	}

	tasksSAEmail := os.Getenv("CLOUD_TASKS_SA_EMAIL")
	if tasksSAEmail == "" {
		return fmt.Errorf("CLOUD_TASKS_SA_EMAIL environment variable not set")
	}

	req := &taskspb.CreateTaskRequest{
		Parent: queuePath,
		Task: &taskspb.Task{
			Name:         queuePath + "/tasks/" + name,
			ScheduleTime: timestamppb.New(at),
			MessageType: &taskspb.Task_HttpRequest{
				HttpRequest: &taskspb.HttpRequest{
					Url:        cloudRunURL + path,
					HttpMethod: taskspb.HttpMethod_POST,
					Body:       payload,
					Headers: map[string]string{
						"Content-Type": "application/json",
					},
					AuthorizationHeader: &taskspb.HttpRequest_OidcToken{
						OidcToken: &taskspb.OidcToken{
							ServiceAccountEmail: tasksSAEmail,
						},
					},
				},
			},
		},
	}

	_, err = client.CreateTask(ctx, req)
	if err != nil {
		return fmt.Errorf("create task: %w", err)
	}

	return nil
}

// verifyTaskToken checks the OIDC token Cloud Tasks signs each delivery with.
func verifyTaskToken(ctx context.Context, r *http.Request) error {
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		return errors.New("no bearer token")
	}
	payload, err := idtoken.Validate(ctx, token, os.Getenv("CLOUD_RUN_URL")+r.URL.Path)
	if err != nil {
		return err
	}
	email, _ := payload.Claims["email"].(string)
	if email == "" || email != os.Getenv("CLOUD_TASKS_SA_EMAIL") {
		return fmt.Errorf("token belongs to %q", email)
	}
	return nil
}
