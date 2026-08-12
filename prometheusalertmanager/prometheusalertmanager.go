package prometheus

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/target/goalert/alert"
	"github.com/target/goalert/integrationkey"
	"github.com/target/goalert/permission"
	"github.com/target/goalert/retry"
	"github.com/target/goalert/util/errutil"
	"github.com/target/goalert/util/log"
	"github.com/target/goalert/validation/validate"
)

/* Example payload

```
{
  "receiver": "goalert",
  "status": "firing",
  "alerts": [
    {
      "status": "firing",
      "labels": {
        "alertname": "InstanceDown",
        "code": "200",
        "instance": "127.0.0.1:9090",
        "job": "prometheus",
        "monitor": "codelab-monitor",
        "severity": "critical"
      },
      "annotations": {
        "details": "127.0.0.1:9090 of job prometheus has been down for more than 1 minute.",
        "summary": "Instance 127.0.0.1:9090 down"
      },
      "startsAt": "2020-08-08T14:32:08.326990857Z",
      "endsAt": "0001-01-01T00:00:00Z",
      "generatorURL": "http://pop-os:9090/graph?g0.expr=promhttp_metric_handler_requests_total+%3E+20\u0026g0.tab=1",
      "fingerprint": "791cec13fcba0368"
    },
    {
      "status": "firing",
      "labels": {
        "alertname": "InstanceDown",
        "code": "200",
        "instance": "localhost:9090",
        "job": "prometheus",
        "monitor": "codelab-monitor",
        "severity": "critical"
      },
      "annotations": {
        "details": "localhost:9090 of job prometheus has been down for more than 1 minute.",
        "summary": "Instance localhost:9090 down"
      },
      "startsAt": "2020-08-08T02:21:08.326990857Z",
      "endsAt": "0001-01-01T00:00:00Z",
      "generatorURL": "http://pop-os:9090/graph?g0.expr=promhttp_metric_handler_requests_total+%3E+20\u0026g0.tab=1",
      "fingerprint": "8df98227bdd81384"
    }
  ],
  "groupLabels": {},
  "commonLabels": {
    "alertname": "InstanceDown",
    "code": "200",
    "job": "prometheus",
    "monitor": "codelab-monitor",
    "severity": "critical"
  },
  "commonAnnotations": {},
  "externalURL": "http://pop-os:9093",
  "version": "4",
  "groupKey": "{}:{}",
  "truncatedAlerts": 0
}
```
*/

type postBody struct {
	Status      string
	ExternalURL string

	Alerts []postBodyAlert

	GroupLabels  map[string]string
	CommonLabels map[string]string

	CommonAnnotations struct {
		Summary string
		Details string
	}
}
type postBodyAlert struct {
	Labels      map[string]string
	Annotations struct {
		Summary string
		Details string
	}
	GeneratorURL string
}

// label fetches a label by key (returns empty string if not present).
func (a postBodyAlert) label(k string) string { return a.Labels[k] }

func (a postBodyAlert) Summary() string {
	if a.Annotations.Summary != "" {
		return a.Annotations.Summary
	}

	return strings.TrimSpace(a.label("alertname") + " " + a.label("instance"))
}
func (a postBodyAlert) gen() string {
	if a.GeneratorURL == "" {
		return ""
	}

	return fmt.Sprintf(" [View](%s)", a.GeneratorURL)
}
func (a postBodyAlert) Details() string {
	if a.Annotations.Details != "" {
		return a.Annotations.Details + a.gen()
	}

	return a.Summary() + a.gen()
}

// identifyingLabel returns the most specific label that distinguishes this
// alert from others in the same group (e.g. "pod", "instance", "container").
// Used to render a compact per-alert line for grouped notifications.
func (a postBodyAlert) identifyingLabel(common map[string]string) (key, val string) {
	for _, k := range []string{"pod", "instance", "container", "node", "host", "service", "job"} {
		if v := a.label(k); v != "" && common[k] != v {
			return k, v
		}
	}
	// fall back to the first non-common label
	for k, v := range a.Labels {
		if common[k] != v {
			return k, v
		}
	}
	return "", ""
}
func (b postBody) Summary() string {
	if b.CommonAnnotations.Summary != "" {
		return b.CommonAnnotations.Summary
	}
	alertname := b.CommonLabels["alertname"]
	if alertname == "" {
		// different alerts grouped together
		first := b.Alerts[0].Summary()
		if len(b.Alerts) > 1 {
			return fmt.Sprintf("%s and %d others", first, len(b.Alerts)-1)
		}
		return first
	}

	// We have a common alertname. Build a useful summary based on grouping.
	if ns := b.CommonLabels["namespace"]; ns != "" {
		if len(b.Alerts) == 1 {
			if s := b.Alerts[0].Summary(); s != "" {
				return s
			}
		}
		return fmt.Sprintf("%s in %s (%d alerts)", alertname, ns, len(b.Alerts))
	}
	if inst := b.CommonLabels["instance"]; inst != "" {
		return alertname + " " + inst
	}

	if len(b.Alerts) == 1 {
		if s := b.Alerts[0].Summary(); s != "" {
			return s
		}
	}
	return fmt.Sprintf("%s (%d alerts)", alertname, len(b.Alerts))
}

// Details builds a human-readable, markdown-formatted body. The raw JSON
// payload is intentionally NOT included — it bloats the alert and is hard
// to read in destinations like Slack. Visit Alertmanager (linked at top)
// for full context.
func (b postBody) Details() string {
	var s strings.Builder

	if b.ExternalURL != "" {
		fmt.Fprintf(&s, "[Prometheus Alertmanager UI](%s)\n\n", b.ExternalURL)
	}

	if b.CommonAnnotations.Details != "" {
		s.WriteString(b.CommonAnnotations.Details + "\n\n")
	}

	// Per-alert lines. For grouped alerts we render as a bullet list using the
	// most identifying label so each row is easy to scan.
	if len(b.Alerts) > 1 {
		fmt.Fprintf(&s, "*%d alerts firing*", len(b.Alerts))
		// add common label context
		var ctxBits []string
		for _, k := range []string{"alertname", "namespace", "service", "severity"} {
			if v := b.CommonLabels[k]; v != "" {
				ctxBits = append(ctxBits, fmt.Sprintf("%s=`%s`", k, v))
			}
		}
		if len(ctxBits) > 0 {
			fmt.Fprintf(&s, " — %s", strings.Join(ctxBits, ", "))
		}
		s.WriteString("\n\n")
		for _, a := range b.Alerts {
			k, v := a.identifyingLabel(b.CommonLabels)
			line := a.Annotations.Summary
			if line == "" {
				if k != "" {
					line = fmt.Sprintf("%s=%s", k, v)
				} else {
					line = a.Summary()
				}
			}
			if a.GeneratorURL != "" {
				fmt.Fprintf(&s, "- %s [view](%s)\n", line, a.GeneratorURL)
			} else {
				fmt.Fprintf(&s, "- %s\n", line)
			}
		}
	} else if len(b.Alerts) == 1 {
		a := b.Alerts[0]
		if a.Annotations.Details != "" {
			s.WriteString(a.Annotations.Details)
			if a.GeneratorURL != "" {
				fmt.Fprintf(&s, "\n\n[view](%s)", a.GeneratorURL)
			}
		} else if a.GeneratorURL != "" {
			fmt.Fprintf(&s, "[view](%s)", a.GeneratorURL)
		}
	}

	return strings.TrimSpace(s.String())
}

func clientError(w http.ResponseWriter, code int, err error) bool {
	if err == nil {
		return false
	}

	http.Error(w, http.StatusText(code), code)
	return true
}

func PrometheusAlertmanagerEventsAPI(aDB *alert.Store, intDB *integrationkey.Store) http.HandlerFunc {

	return func(w http.ResponseWriter, r *http.Request) {

		ctx := r.Context()

		err := permission.LimitCheckAny(ctx, permission.Service)
		if errutil.HTTPError(ctx, w, err) {
			return
		}
		serviceID := permission.ServiceID(ctx)

		var body postBody
		var buf bytes.Buffer
		err = json.NewDecoder(io.TeeReader(r.Body, &buf)).Decode(&body)
		if clientError(w, http.StatusBadRequest, err) {
			log.Logf(ctx, "bad request from prometheus alertmanager: %v", err)
			return
		}

		var status alert.Status
		switch body.Status {
		case "firing":
			status = alert.StatusTriggered
		case "resolved":
			status = alert.StatusClosed
		default:
			log.Logf(ctx, "bad request from prometheus alertmanager: missing or invalid state")
			http.Error(w, "invalid state", http.StatusBadRequest)
			return
		}

		data := make([]byte, buf.Len())
		copy(data, buf.Bytes())
		buf.Reset()
		err = json.Indent(&buf, data, "", "  ")
		if err == nil {
			data = buf.Bytes()
		}
		_ = data // raw payload no longer embedded in details (kept around to preserve JSON validation above).

		summary := validate.SanitizeText(body.Summary(), alert.MaxSummaryLength)
		msg := &alert.Alert{
			Summary:   summary,
			Details:   validate.SanitizeText(body.Details(), alert.MaxDetailsLength),
			Status:    status,
			Source:    alert.SourcePrometheusAlertmanager,
			ServiceID: serviceID,
			Dedup:     alert.NewUserDedup(summary),
		}

		err = retry.DoTemporaryError(func(int) error {
			_, _, err = aDB.CreateOrUpdate(ctx, msg)
			return err
		},
			retry.Log(ctx),
			retry.Limit(10),
			retry.FibBackoff(time.Second),
		)
		if errutil.HTTPError(ctx, w, errors.Wrap(err, "create or update alert for prometheus alertmanager")) {
			return
		}
	}
}
