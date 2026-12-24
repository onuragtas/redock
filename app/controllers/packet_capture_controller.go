package controllers

import (
	"errors"
	"time"

	"redock/packet_capture"
	"redock/platform/memory"
	"redock/vpn_server"

	"github.com/gofiber/fiber/v2"
)

// Packet capture records a VPN peer's raw packets to a pcap file (admin only,
// under the /v1/vpn group). Files hold the peer's traffic, so they are never
// served outside these routes.

func captureManager(c *fiber.Ctx) (*packet_capture.Manager, error) {
	m := packet_capture.GetManager()
	if m == nil {
		return nil, c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": true, "msg": "packet capture not initialized"})
	}
	return m, nil
}

func captureError(c *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, packet_capture.ErrNotFound):
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": err.Error()})
	case errors.Is(err, packet_capture.ErrTooMany), errors.Is(err, packet_capture.ErrDiskBudget):
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": true, "msg": err.Error()})
	default:
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
}

// GetPacketCaptures handles GET /v1/vpn/captures.
func GetPacketCaptures(c *fiber.Ctx) error {
	m, err := captureManager(c)
	if m == nil {
		return err
	}
	return c.JSON(fiber.Map{"error": false, "data": m.List()})
}

// StartPacketCapture handles POST /v1/vpn/captures.
func StartPacketCapture(c *fiber.Ctx) error {
	m, err := captureManager(c)
	if m == nil {
		return err
	}
	var body struct {
		UserID          uint `json:"user_id"`
		DurationMinutes int  `json:"duration_minutes"`
		MaxMB           int  `json:"max_mb"`
	}
	if err := c.BodyParser(&body); err != nil || body.UserID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "user_id is required"})
	}
	if body.DurationMinutes < 0 || body.MaxMB < 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "duration and size must be positive"})
	}
	vm := vpn_server.GetManager()
	if vm == nil {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": true, "msg": "VPN manager not initialized"})
	}
	db, err := vm.GetDB()
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	user, err := memory.FindByID[*vpn_server.VPNUser](db, "vpn_users", body.UserID)
	if err != nil || user == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": "VPN user not found"})
	}
	capture, err := m.Start(packet_capture.StartOptions{
		ServerID: user.ServerID,
		UserID:   user.ID,
		Username: user.Username,
		ClientIP: user.Address,
		Duration: time.Duration(body.DurationMinutes) * time.Minute,
		MaxBytes: int64(body.MaxMB) << 20,
	})
	if err != nil {
		return captureError(c, err)
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"error": false, "data": capture})
}

// StopPacketCapture handles POST /v1/vpn/captures/:id/stop.
func StopPacketCapture(c *fiber.Ctx) error {
	m, err := captureManager(c)
	if m == nil {
		return err
	}
	capture, err := m.Stop(c.Params("id"))
	if err != nil {
		return captureError(c, err)
	}
	return c.JSON(fiber.Map{"error": false, "data": capture})
}

// DownloadPacketCapture handles GET /v1/vpn/captures/:id/download.
func DownloadPacketCapture(c *fiber.Ctx) error {
	m, err := captureManager(c)
	if m == nil {
		return err
	}
	id := c.Params("id")
	path, err := m.FilePath(id)
	if err != nil {
		return captureError(c, err)
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Download(path, "redock-"+id+".pcap")
}

// DeletePacketCapture handles DELETE /v1/vpn/captures/:id.
func DeletePacketCapture(c *fiber.Ctx) error {
	m, err := captureManager(c)
	if m == nil {
		return err
	}
	if err := m.Delete(c.Params("id")); err != nil {
		return captureError(c, err)
	}
	return c.JSON(fiber.Map{"error": false, "msg": "deleted"})
}
