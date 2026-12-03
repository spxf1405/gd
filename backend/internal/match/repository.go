package match

import (
	"backend/internal/db"
	matchpb "backend/internal/gen/match/v1"
	tournamentpb "backend/internal/gen/tournament/v1"
	"backend/internal/logger"
	"backend/internal/repository"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

type MatchRepository struct {
	*repository.BaseRepository[*matchpb.Match]
}

func NewRepository(db *db.DB) *MatchRepository {
	return &MatchRepository{
		BaseRepository: repository.NewBaseRepository[*matchpb.Match](db),
	}
}

func (r *MatchRepository) GetMatchesByRoundIDs(ctx context.Context, roundIds []string) ([]*matchpb.Match, error) {
	uuids := []uuid.UUID{}

	for _, roundId := range roundIds {
		parsed, err := uuid.Parse(roundId)
		if err != nil {
			return nil, err
		}
		uuids = append(uuids, parsed)
	}

	query := `
		SELECT id, round_id, position_x, position_y, match_index, display_order FROM gd_matches WHERE round_id = ANY($1)
	`

	log.Println()
	rows, err := r.DB.Pool.Query(ctx, query, roundIds)

	if err != nil {
		return nil, err
	}

	defer rows.Close()

	matches := []*matchpb.Match{}

	for rows.Next() {
		match := &matchpb.Match{}

		var positionX, positionY, matchIndex, displayOrder sql.NullInt32

		err := rows.Scan(
			&match.Id,
			&match.RoundId,
			&positionX,
			&positionY,
			&matchIndex,
			&displayOrder,
		)

		if err != nil {
			return nil, err
		}

		if !positionX.Valid || !positionY.Valid || !matchIndex.Valid || !displayOrder.Valid {
			return nil, fmt.Errorf("position is NULL: match_id=%s", match.Id)
		}

		match.MatchIndex = matchIndex.Int32

		match.Position = &matchpb.Position{
			X: positionX.Int32,
			Y: positionY.Int32,
		}

		match.DisplayOrder = displayOrder.Int32
		matches = append(matches, match)
	}

	return matches, nil
}

func (r *MatchRepository) AddMatches(ctx context.Context, matches []*matchpb.Match) error {
	for _, match := range matches {
		match.Id = uuid.NewString()
	}

	logger.Dump(matches)

	tx, err := r.DB.Pool.Begin(ctx)

	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	batch := &pgx.Batch{}

	insertMatchesQuery := `INSERT INTO gd_matches (id, round_id, display_order, match_index, round, side, is_auto_win, is_skipped, position_x, position_y) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`
	insertMatchParticipantsQuery := `INSERT INTO gd_match_participants (participant_id, match_id, slot, score, is_winner) values ($1, $2, $3, $4, $5)`

	for _, match := range matches {
		batch.Queue(insertMatchesQuery, match.Id, match.RoundId, match.DisplayOrder, match.MatchIndex, match.Round, match.Side, match.IsAutoWin, match.IsSkipped, match.Position.X, match.Position.Y)
		for _, p := range match.Participants {
			if p.Id != "" {
				logger.Dump(p.PlayerId)
				batch.Queue(insertMatchParticipantsQuery, p.Id, match.Id, p.Slot, p.Score, p.IsWinner)
			}
		}
	}

	br := tx.SendBatch(ctx, batch)

	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			fmt.Printf("batch query %d failed: %v\n", i, err)
			br.Close()
			return err
		}

		fmt.Printf("batch query %d OK\n", i)
	}

	if err := br.Close(); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	return nil
}

func (r *MatchRepository) setWinner(ctx context.Context, matchId string, winnerParticipantId string, player1Score int, player2Score int) error {
	tx, err := r.DB.Pool.Begin(ctx)

	if err != nil {
		logger.Error("cant create tx")
		return err
	}

	defer tx.Rollback(ctx)

	var selectMatchForUpdateQuery = `
		SELECT
			t.status AS tournament_status,
			r.race_to,
			m.status AS match_status,

			COALESCE(
				(
					SELECT json_agg(
						json_build_object(
							'participant_id', p.id,
							'participant_name', pl.name,
							'slot', mp.slot,
							'score', mp.score,
							'is_winner', mp.is_winner
						)
						ORDER BY mp.slot
					)
					FROM gd_match_participants mp
					JOIN gd_participants p
						ON p.id = mp.participant_id
					JOIN gd_players pl
						ON pl.id = p.player_id
					WHERE mp.match_id = m.id
				),
				'[]'::json
			) AS participants,

			json_build_object(
				'winner_next_match',
				(
					SELECT json_build_object(
						'id', wm.id,
						'status', wm.status
					)
					FROM gd_matches wm
					WHERE wm.id = m.winner_next_match_id
				),
				'loser_next_match',
				(
					SELECT json_build_object(
						'id', lm.id,
						'status', lm.status
					)
					FROM gd_matches lm
					WHERE lm.id = m.loser_next_match_id
				)
			) AS next_matches

		FROM gd_matches m
		JOIN gd_rounds r
			ON r.id = m.round_id
		JOIN gd_brackets b
			ON b.id = r.bracket_id
		JOIN gd_tournaments t
			ON t.id = b.tournament_id

		WHERE m.id = $1

		FOR UPDATE OF m;
	`

	var tournamentStatus, roundRaceTo, matchStatus sql.NullInt32

	type Participant struct {
		ParticipantID   string `json:"participant_id"`
		ParticipantName string `json:"participant_name"`
		Slot            int    `json:"slot"`
		Score           int    `json:"score"`
		IsWinner        bool   `json:"isWinner"`
	}

	type NextMatch struct {
		ID     string `json:"id"`
		Status int16  `json:"status"`
	}

	type NextMatches struct {
		Winner *NextMatch `json:"winner_next_match"`
		Loser  *NextMatch `json:"loser_next_match"`
	}

	var participants []Participant
	var participantsRaw []byte

	var nextMatches NextMatches
	var nextMatchesRaw []byte

	err = tx.QueryRow(ctx, selectTournamentQuery, matchId).Scan(&tournamentStatus, &roundRaceTo, &matchStatus, &participantsRaw, &nextMatchesRaw)

	if err != nil {
		logger.Error("error", zap.Error(err))
		return err
	}

	err = json.Unmarshal(participantsRaw, &participants)
	if err != nil {
		logger.Error("participants are not correct")
		return err
	}

	err = json.Unmarshal(nextMatchesRaw, &nextMatches)
	if err != nil {
		logger.Error("participants are not correct")
		return err
	}

	if len(participants) != 2 {
		var eMsg = "participants are not correct"
		logger.Error(eMsg)
		return errors.New(eMsg)
	}

	isWinnerIdExist := false
	isExistingWinner := false

	for _, participant := range participants {
		if participant.ParticipantID == winnerParticipantId {
			isWinnerIdExist = true
		}
	}

	if nextMatches.Loser.Status == int16(matchpb.Status_COMPLETED) || nextMatches.Loser.Status == int16(matchpb.Status_WALKOVER) {
		var eMsg = "The loser's next match is already finished. You cannot perform this action!"
		logger.Error(eMsg)
		return errors.New(eMsg)
	}

	if nextMatches.Winner.Status == int16(matchpb.Status_COMPLETED) || nextMatches.Winner.Status == int16(matchpb.Status_WALKOVER) {
		var eMsg = "The winner's next match is already finished. You cannot perform this action!"
		logger.Error(eMsg)
		return errors.New(eMsg)
	}

	if !isWinnerIdExist {
		var eMsg = "winner doesn't exist"
		logger.Error(eMsg)
		return errors.New(eMsg)
	}

	if !tournamentStatus.Valid || tournamentStatus.Int32 != int32(tournamentpb.TournamentStatus_TOURNAMENT_STATUS_RUNNING) {
		var eMsg = "tournament aren't running"
		logger.Error(eMsg)
		return errors.New(eMsg)
	}

	if !roundRaceTo.Valid {
		var eMsg = "raceTo weren't detected"
		logger.Error(eMsg)
		return errors.New(eMsg)
	}

	raceTo := int(roundRaceTo.Int32)

	if player1Score < 0 || player2Score < 0 ||
		player1Score > raceTo || player2Score > raceTo ||
		(player1Score == raceTo && player2Score == raceTo) {
		return errors.New("invalid match score")
	}

	if err := tx.Commit(ctx); err != nil {
		logger.Error("can't commit transaction")
		return err
	}

	return nil
}
