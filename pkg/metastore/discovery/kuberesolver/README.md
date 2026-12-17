# kuberesolver

Copied from github.com/sercand/kuberesolver/v5, with these changes:

- Removed grpc specific bits
- The service account token is re-read every minute instead of on fsnotify events
