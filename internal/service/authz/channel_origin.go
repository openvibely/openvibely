package authz

import "github.com/openvibely/openvibely/internal/models"

// VerifiedChannelOrigin identifies channels whose authenticated tasks must carry
// a current admin-attested sender binding snapshot.
func VerifiedChannelOrigin(origin string) bool {
	return origin == models.TaskOriginEmail || origin == models.TaskOriginDiscord || origin == models.TaskOriginTelegram
}
