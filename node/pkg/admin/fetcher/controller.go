package fetcher

import (
	"strconv"

	"bisonai.com/orakl/node/pkg/admin/utils"
	"bisonai.com/orakl/node/pkg/bus"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog/log"
)

func start(c *fiber.Ctx) error {
	msg, err := utils.SendMessage(c, bus.FETCHER, bus.START_FETCHER_APP, nil)
	if err != nil {
		log.Error().Err(err).Str("Player", "Admin").Msg("failed to send message to fetcher")
		return c.Status(fiber.StatusInternalServerError).SendString("failed to start fetcher: " + err.Error())
	}
	resp := <-msg.Response
	if !resp.Success {
		log.Error().Str("Player", "Admin").Msg("failed to start fetcher")
		return c.Status(responseErrorStatus(resp)).SendString("failed to start fetcher: " + resp.Args["error"].(string))
	}
	return c.SendString("fetcher started: " + strconv.FormatBool(resp.Success))
}

func stop(c *fiber.Ctx) error {
	msg, err := utils.SendMessage(c, bus.FETCHER, bus.STOP_FETCHER_APP, nil)
	if err != nil {
		log.Error().Err(err).Str("Player", "Admin").Msg("failed to send message to fetcher")
		return c.Status(fiber.StatusInternalServerError).SendString("failed to stop fetcher: " + err.Error())
	}
	resp := <-msg.Response

	if !resp.Success {
		log.Error().Str("Player", "Admin").Msg("failed to stop fetcher")
		return c.Status(responseErrorStatus(resp)).SendString("failed to stop fetcher: " + resp.Args["error"].(string))
	}
	return c.SendString("fetcher stopped: " + strconv.FormatBool(resp.Success))
}

func refresh(c *fiber.Ctx) error {
	msg, err := utils.SendMessage(c, bus.FETCHER, bus.REFRESH_FETCHER_APP, nil)
	if err != nil {
		log.Error().Err(err).Str("Player", "Admin").Msg("failed to send message to fetcher")
		return c.Status(fiber.StatusInternalServerError).SendString("failed to refresh fetcher: " + err.Error())
	}
	resp := <-msg.Response

	if !resp.Success {
		log.Error().Str("Player", "Admin").Msg("failed to refresh fetcher")
		return c.Status(responseErrorStatus(resp)).SendString("failed to refresh fetcher: " + resp.Args["error"].(string))
	}
	return c.SendString("fetcher refreshed: " + strconv.FormatBool(resp.Success))
}

// update restarts only what the synced config changed, unlike refresh.
func update(c *fiber.Ctx) error {
	msg, err := utils.SendMessage(c, bus.FETCHER, bus.UPDATE_FETCHER_APP, nil)
	if err != nil {
		log.Error().Err(err).Str("Player", "Admin").Msg("failed to send message to fetcher")
		return c.Status(fiber.StatusInternalServerError).SendString("failed to update fetcher: " + err.Error())
	}
	resp := <-msg.Response
	if !resp.Success {
		log.Error().Str("Player", "Admin").Msg("failed to update fetcher")
		return c.Status(responseErrorStatus(resp)).SendString("failed to update fetcher: " + resp.Args["error"].(string))
	}
	summary, _ := resp.Args["summary"].(string)
	return c.SendString("fetcher updated: " + summary)
}

// responseErrorStatus maps a failed fetcher lifecycle response to an HTTP status:
// 409 when another start/stop/refresh is still running, else 500.
func responseErrorStatus(resp bus.MessageResponse) int {
	if errMsg, ok := resp.Args["error"].(string); ok && errMsg == errorSentinel.ErrFetcherLifecycleInProgress.Error() {
		return fiber.StatusConflict
	}
	return fiber.StatusInternalServerError
}
