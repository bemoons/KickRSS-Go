package services

import (
	"database/sql"
	"encoding/json"
	"log"
	"sort"
	"strings"
	"time"

	"kickrss/config"
	"kickrss/crud"
	"kickrss/db"
)

func RunMaintenanceForFeed(feedID int) ([]map[string]interface{}, error) {
	promoteThreshold := config.GlobalConfig.Classify.PromoteThreshold
	if promoteThreshold == 0 {
		promoteThreshold = 5
	}
	log.Printf("[Maintenance] Running maintenance for feed %d (threshold=%d)", feedID, promoteThreshold)

	feed, err := crud.GetFeedByID(feedID)
	if err != nil || feed == nil || feed.Enabled == 0 || feed.NeedClassification == 0 {
		return nil, nil
	}

	var results []map[string]interface{}

	// Step 1: Promote recurring topics from recent uncategorized entries
	recentUncategorized, err := crud.GetRecentUncategorizedEntries(feedID, 14)
	if err != nil {
		log.Printf("[Maintenance] Failed to fetch recent uncategorized entries for feed %d: %s", feedID, err)
	} else if len(recentUncategorized) == 0 {
		log.Printf("[Maintenance] No recent uncategorized entries for feed %d", feedID)
	} else {
		log.Printf("[Maintenance] Found %d recent uncategorized entries for feed %d", len(recentUncategorized), feedID)

		var entriesList []map[string]interface{}
		allowedIDs := make(map[int]bool)
		for _, row := range recentUncategorized {
			entriesList = append(entriesList, map[string]interface{}{
				"id":    row.ID,
				"title": row.Title,
			})
			allowedIDs[row.ID] = true
		}

		promotions, errPromo := IdentifyPromotableTopics(entriesList, promoteThreshold)
		if errPromo != nil {
			log.Printf("[Maintenance] AI topic promotion failed for feed %d: %s", feedID, errPromo)
		} else {
			for _, promo := range promotions {
				categoryName := strings.TrimSpace(promo.CategoryName)
				if categoryName == "" || categoryName == "未归类" || len(promo.EntryIDs) == 0 {
					continue
				}

				// Filter valid IDs belonging to recent list
				var validIDs []int
				for _, eid := range promo.EntryIDs {
					var intID int
					switch v := eid.(type) {
					case float64:
						intID = int(v)
					case int:
						intID = v
					case int64:
						intID = int(v)
					}
					if allowedIDs[intID] {
						validIDs = append(validIDs, intID)
					}
				}

				if len(validIDs) < promoteThreshold {
					log.Printf("[Maintenance] Skipping promotion of '%s' because valid entry count (%d) is below threshold (%d)", categoryName, len(validIDs), promoteThreshold)
					continue
				}

				log.Printf("[Maintenance] Promoting category '%s' with %d entries for feed %d", categoryName, len(validIDs), feedID)

				// Save to DB and move entries
				var categoryID int
				err := db.DB.QueryRow("SELECT id FROM categories WHERE feed_id = ? AND name = ?", feedID, categoryName).Scan(&categoryID)
				if err == sql.ErrNoRows {
					now := time.Now().UTC().Format(time.RFC3339)
					res, errInsert := db.DB.Exec("INSERT INTO categories (feed_id, name, is_default, created_at) VALUES (?, ?, 0, ?)", feedID, categoryName, now)
					if errInsert != nil {
						log.Printf("[Maintenance] Failed to insert category '%s': %s", categoryName, errInsert)
						continue
					}
					lastID, _ := res.LastInsertId()
					categoryID = int(lastID)
				}

				moved, errMove := crud.MoveEntriesToCategory(validIDs, categoryID)
				if errMove != nil {
					log.Printf("[Maintenance] Failed to move entries to category: %s", errMove)
					continue
				}

				results = append(results, map[string]interface{}{
					"category_name": categoryName,
					"category_id":   categoryID,
					"moved_count":   moved,
				})
			}
		}
	}

	// Step 2: Always run duplicate merging, stale category retirement, and empty category cleanup
	if err := MergeDuplicateCategories(feedID); err != nil {
		log.Printf("[Maintenance] Failed to merge duplicate categories for feed %d: %s", feedID, err)
	}
	if err := RetireStaleCategories(feedID); err != nil {
		log.Printf("[Maintenance] Failed to retire stale categories for feed %d: %s", feedID, err)
	}
	if err := crud.CleanEmptyCategories(feedID); err != nil {
		log.Printf("[Maintenance] Failed to clean empty categories for feed %d: %s", feedID, err)
	}

	return results, nil
}

func MergeDuplicateCategories(feedID int) error {
	log.Printf("[Maintenance] Checking for duplicate categories to merge for feed %d", feedID)

	rows, err := db.DB.Query("SELECT id, name FROM categories WHERE feed_id = ? AND is_default = 0", feedID)
	if err != nil {
		return err
	}
	defer rows.Close()

	catMap := make(map[string]int)
	var categoryNames []string
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			catMap[name] = id
			categoryNames = append(categoryNames, name)
		}
	}

	if len(categoryNames) < 2 {
		return nil
	}

	merges, err := IdentifyDuplicateCategories(categoryNames)
	if err != nil {
		return err
	}

	for _, m := range merges {
		sourceName := strings.TrimSpace(m.Source)
		targetName := strings.TrimSpace(m.Target)

		sourceID, ok1 := catMap[sourceName]
		targetID, ok2 := catMap[targetName]

		if ok1 && ok2 && sourceID != targetID {
			log.Printf("[Maintenance] Merging category '%s' (id=%d) into '%s' (id=%d) for feed %d", sourceName, sourceID, targetName, targetID, feedID)
			
			tx, errTx := db.DB.Begin()
			if errTx != nil {
				return errTx
			}
			// 1. Move entries
			_, errTx = tx.Exec("UPDATE entries SET category_id = ? WHERE category_id = ?", targetID, sourceID)
			if errTx != nil {
				tx.Rollback()
				return errTx
			}
			// 2. Delete source category
			_, errTx = tx.Exec("DELETE FROM categories WHERE id = ?", sourceID)
			if errTx != nil {
				tx.Rollback()
				return errTx
			}
			tx.Commit()

			// Update map
			delete(catMap, sourceName)
		}
	}

	return nil
}

// RetireStaleCategories retires inactive / outdated niche drawers (older than 14 days)
// and uses AI to merge their historical entries into the closest evergreen category.
func RetireStaleCategories(feedID int) error {
	log.Printf("[Maintenance] Checking stale categories to retire for feed %d", feedID)

	nowUTC := time.Now().UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	cutoff14d := nowUTC.AddDate(0, 0, -14).Format(time.RFC3339)
	cutoff7d := nowUTC.AddDate(0, 0, -7).Format(time.RFC3339)

	rows, err := db.DB.Query(`
		SELECT c.id, c.name, COALESCE(c.created_at, ''),
		       SUM(CASE WHEN e.fetched_at >= ? THEN 1 ELSE 0 END) as d14,
		       SUM(CASE WHEN e.fetched_at >= ? THEN 1 ELSE 0 END) as d7
		FROM categories c
		LEFT JOIN entries e ON e.category_id = c.id
		WHERE c.feed_id = ? AND c.is_default = 0
		GROUP BY c.id
	`, cutoff14d, cutoff7d, feedID)
	if err != nil {
		return err
	}
	defer rows.Close()

	type catStat struct {
		id        int
		name      string
		createdAt string
		d14       int
		d7        int
		isOld     bool
		retire    bool
	}
	var stats []catStat
	total14d := 0
	for rows.Next() {
		var s catStat
		if err := rows.Scan(&s.id, &s.name, &s.createdAt, &s.d14, &s.d7); err == nil {
			s.isOld = s.createdAt != "" && s.createdAt < cutoff14d
			total14d += s.d14
			stats = append(stats, s)
		}
	}
	rows.Close()

	// Always keep at least 3 custom categories
	if len(stats) <= 3 {
		return nil
	}

	// Mark stale categories that are older than the 14-day protection period
	keepCount := len(stats)
	for i := range stats {
		if !stats[i].isOld {
			continue
		}
		isAbsLow := stats[i].d14 < 3 || (stats[i].d7 == 0 && stats[i].d14 < 12)
		isRelLow := total14d >= 100 && stats[i].d14 < 15 && float64(stats[i].d14)/float64(total14d) < 0.01
		if (isAbsLow || isRelLow) && keepCount > 3 {
			stats[i].retire = true
			keepCount--
		}
	}

	// Cap active custom drawers at max 12 by retiring the lowest-activity old categories
	const maxEvergreenDrawers = 12
	if keepCount > maxEvergreenDrawers {
		var excessIndices []int
		for i := range stats {
			if !stats[i].retire && stats[i].isOld {
				excessIndices = append(excessIndices, i)
			}
		}
		sort.Slice(excessIndices, func(a, b int) bool {
			return stats[excessIndices[a]].d14 < stats[excessIndices[b]].d14
		})
		for _, idx := range excessIndices {
			if keepCount <= maxEvergreenDrawers {
				break
			}
			stats[idx].retire = true
			keepCount--
		}
	}

	var staleList []catStat
	var evergreenNames []string
	evergreenMap := make(map[string]int)
	evergreenLowerMap := make(map[string]int)

	for _, s := range stats {
		if s.retire {
			staleList = append(staleList, s)
		} else {
			evergreenNames = append(evergreenNames, s.name)
			evergreenMap[s.name] = s.id
			evergreenLowerMap[strings.ToLower(s.name)] = s.id
		}
	}

	if len(staleList) == 0 || len(evergreenNames) == 0 {
		return nil
	}

	defaultCatID, err := crud.GetDefaultCategory(feedID)
	if err != nil {
		return err
	}

	var staleNames []string
	for _, s := range staleList {
		staleNames = append(staleNames, s.name)
	}

	log.Printf("[Maintenance] Feed %d retiring %d stale categories: %v -> evergreen pool: %v", feedID, len(staleNames), staleNames, evergreenNames)

	mappings, err := MapStaleCategoriesToEvergreen(staleNames, evergreenNames)
	if err != nil {
		log.Printf("[Maintenance] AI mapping for stale categories failed for feed %d (will fallback to 未归类): %s", feedID, err)
	}

	targetBySource := make(map[string]string)
	for _, m := range mappings {
		src := strings.TrimSpace(m.Source)
		tgt := strings.TrimSpace(m.Target)
		if src != "" && tgt != "" {
			targetBySource[src] = tgt
		}
	}

	for _, s := range staleList {
		targetID := defaultCatID
		targetLabel := "未归类"
		if tgtName, ok := targetBySource[s.name]; ok && tgtName != "未归类" {
			if tid, ok2 := evergreenMap[tgtName]; ok2 {
				targetID = tid
				targetLabel = tgtName
			} else if tid, ok3 := evergreenLowerMap[strings.ToLower(tgtName)]; ok3 {
				targetID = tid
				targetLabel = tgtName
			}
		}

		log.Printf("[Maintenance] Retiring stale category '%s' (id=%d, d14=%d, d7=%d) -> merging into '%s' (id=%d) for feed %d",
			s.name, s.id, s.d14, s.d7, targetLabel, targetID, feedID)

		tx, errTx := db.DB.Begin()
		if errTx != nil {
			log.Printf("[Maintenance] Failed to begin tx retiring category %d: %s", s.id, errTx)
			continue
		}
		_, errTx = tx.Exec("UPDATE entries SET category_id = ?, classified_at = COALESCE(classified_at, ?) WHERE category_id = ?", targetID, nowStr, s.id)
		if errTx != nil {
			tx.Rollback()
			log.Printf("[Maintenance] Failed to move entries from stale category %d: %s", s.id, errTx)
			continue
		}
		_, errTx = tx.Exec("DELETE FROM categories WHERE id = ?", s.id)
		if errTx != nil {
			tx.Rollback()
			log.Printf("[Maintenance] Failed to delete stale category %d: %s", s.id, errTx)
			continue
		}
		if errTx = tx.Commit(); errTx != nil {
			log.Printf("[Maintenance] Failed to commit retirement of category %d: %s", s.id, errTx)
		}
	}

	return nil
}

func BuildUserInterestProfile() error {
	if !config.GlobalConfig.InterestProfileEnabled {
		log.Printf("[Maintenance] Reading profile function is disabled. Skipping LLM interest profile builder.")
		return nil
	}

	log.Printf("[Maintenance] Building user interest profile...")

	query := `
		SELECT
			e.id AS entry_id,
			e.title,
			e.attention AS ai_attention,
			e.published_at,
			f.title AS feed_name,
			g.active_dwell_ms,
			g.scrolled_pct,
			g.scrolled_to_bottom,
			g.opened_original,
			g.favorited,
			g.manual_bump
		FROM entries e
		JOIN engagement g ON g.entry_id = e.id
		JOIN feeds f ON f.id = e.feed_id
		WHERE e.fetched_at > datetime('now', '-30 days')
		  AND g.opened = 1
	`
	rows, err := db.DB.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()

	var engagementList []map[string]interface{}
	for rows.Next() {
		var entryID, activeDwellMs, scrolledToBottom, openedOriginal, favorited int
		var title, aiAttention, publishedAt, feedName string
		var scrolledPct float64
		var manualBump sql.NullString

		if err := rows.Scan(&entryID, &title, &aiAttention, &publishedAt, &feedName, &activeDwellMs, &scrolledPct, &scrolledToBottom, &openedOriginal, &favorited, &manualBump); err != nil {
			log.Printf("[Maintenance] Failed to scan engagement row: %s", err)
			continue
		}

		bumpVal := ""
		if manualBump.Valid {
			bumpVal = manualBump.String
		}

		engagementList = append(engagementList, map[string]interface{}{
			"entry_id":           entryID,
			"title":              title,
			"ai_attention":       aiAttention,
			"published_at":       publishedAt,
			"feed_name":          feedName,
			"active_dwell_ms":    activeDwellMs,
			"scrolled_pct":       scrolledPct,
			"scrolled_to_bottom": scrolledToBottom,
			"opened_original":    openedOriginal,
			"favorited":          favorited,
			"manual_bump":        bumpVal,
		})
	}

	if len(engagementList) < 5 {
		fallbackQuery := `
			SELECT
				e.id AS entry_id,
				e.title,
				'' AS ai_attention,
				e.published_at,
				f.title AS feed_name,
				60000 AS active_dwell_ms,
				0.8 AS scrolled_pct,
				1 AS scrolled_to_bottom,
				0 AS opened_original,
				0 AS favorited,
				'read' AS manual_bump
			FROM entries e
			JOIN feeds f ON f.id = e.feed_id
			ORDER BY e.fetched_at DESC
			LIMIT 50
		`
		fbRows, fbErr := db.DB.Query(fallbackQuery)
		if fbErr == nil {
			defer fbRows.Close()
			for fbRows.Next() {
				var entryID, activeDwellMs, scrolledToBottom, openedOriginal, favorited int
				var title, aiAttention, publishedAt, feedName, bumpVal string
				var scrolledPct float64
				if err := fbRows.Scan(&entryID, &title, &aiAttention, &publishedAt, &feedName, &activeDwellMs, &scrolledPct, &scrolledToBottom, &openedOriginal, &favorited, &bumpVal); err == nil {
					engagementList = append(engagementList, map[string]interface{}{
						"entry_id":           entryID,
						"title":              title,
						"ai_attention":       aiAttention,
						"published_at":       publishedAt,
						"feed_name":          feedName,
						"active_dwell_ms":    activeDwellMs,
						"scrolled_pct":       scrolledPct,
						"scrolled_to_bottom": scrolledToBottom,
						"opened_original":    openedOriginal,
						"favorited":          favorited,
						"manual_bump":        bumpVal,
					})
				}
			}
		}
	}

	if len(engagementList) == 0 {
		log.Printf("[Maintenance] Cold start: no engagement or entries data. Skipping LLM interest profile builder.")
		return nil
	}

	snapshot, err := AggregateUserInterestsSnapshot(engagementList)
	if err != nil {
		return err
	}

	// Post-processing: match entries back to topics
	processTopicItem := func(topicItem map[string]interface{}) {
		topicName, _ := topicItem["topic"].(string)
		var matchedIDs []int

		// Split topic name into keywords (runes of length >= 2) for fuzzy lookup
		runes := []rune(topicName)
		var keywords []string
		for i := 0; i < len(runes)-1; i++ {
			kw := string(runes[i : i+2])
			if len(strings.TrimSpace(kw)) >= 2 {
				keywords = append(keywords, kw)
			}
		}
		if len(keywords) == 0 && len(topicName) > 0 {
			keywords = append(keywords, topicName)
		}

		for _, eng := range engagementList {
			title, _ := eng["title"].(string)
			feed, _ := eng["feed_name"].(string)
			entryID, _ := eng["entry_id"].(int)

			matches := false
			for _, kw := range keywords {
				if strings.Contains(title, kw) || strings.Contains(feed, kw) {
					matches = true
					break
				}
			}
			if matches {
				matchedIDs = append(matchedIDs, entryID)
			}
		}

		// Limit to top 20 entries
		if len(matchedIDs) > 20 {
			matchedIDs = matchedIDs[:20]
		}
		if matchedIDs == nil {
			matchedIDs = []int{}
		}
		topicItem["entry_ids"] = matchedIDs
	}

	for _, item := range snapshot.HighInterest {
		processTopicItem(item)
	}
	for _, item := range snapshot.LowInterest {
		processTopicItem(item)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	todayStr := time.Now().Format("2006-01-02")

	// Calculate high/low engagement metrics for stats
	highEng := 0
	lowEng := 0
	for _, eng := range engagementList {
		dwell := eng["active_dwell_ms"].(int)
		scrolled := eng["scrolled_pct"].(float64)
		opened := eng["opened_original"].(int)
		fav := eng["favorited"].(int)

		if dwell > 45000 || scrolled > 0.8 || opened == 1 || fav == 1 {
			highEng++
		} else if dwell < 10000 && scrolled < 0.3 {
			lowEng++
		}
	}

	topicsMap := map[string]interface{}{
		"high_interest":      snapshot.HighInterest,
		"low_interest":       snapshot.LowInterest,
		"concentration_note": snapshot.ConcentrationNote,
	}
	topicsBytes, _ := json.Marshal(topicsMap)

	_, err = db.DB.Exec(`
		INSERT INTO user_interests (snapshot_date, total_articles, high_engagement, low_engagement, topics_json, prompt_text, generated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(snapshot_date) DO UPDATE SET
			total_articles = excluded.total_articles,
			high_engagement = excluded.high_engagement,
			low_engagement = excluded.low_engagement,
			topics_json = excluded.topics_json,
			prompt_text = excluded.prompt_text,
			generated_at = excluded.generated_at
	`, todayStr, len(engagementList), highEng, lowEng, string(topicsBytes), snapshot.AttentionGuide, now)

	if err != nil {
		return err
	}

	log.Println("[Maintenance] Successfully updated user interest profile snapshot in database.")
	return nil
}

func RunAllFeedsMaintenance() (map[int][]map[string]interface{}, error) {
	log.Println("[Maintenance] Running daily maintenance job for all feeds")
	
	// 1. Reset classification for all uncategorized entries
	if err := ResetUncategorizedEntriesClassification(); err != nil {
		log.Printf("[Maintenance] Failed to reset uncategorized entries: %s", err)
	}

	feeds, err := crud.ListFeeds()
	if err != nil {
		return nil, err
	}

	// 2. Re-classify those entries first so they map to existing drawers if possible
	for _, feed := range feeds {
		if feed.Enabled == 1 && feed.NeedClassification == 1 {
			// Ensure the feed is seeded first (if LLM wasn't configured previously)
			if feed.Seeded == 0 {
				if errSeed := EnsureFeedSeeded(feed.ID); errSeed != nil {
					log.Printf("[Maintenance] Auto-seeding failed for feed %d: %s", feed.ID, errSeed)
				}
			}
			ClassifyFeedEntries(feed.ID)
		}
	}

	// 3. Perform topic promotion, merging and cleaning
	report := make(map[int][]map[string]interface{})
	for _, feed := range feeds {
		if feed.Enabled == 0 || feed.NeedClassification == 0 {
			continue
		}
		res, err := RunMaintenanceForFeed(feed.ID)
		if err != nil {
			log.Printf("[Maintenance] Maintenance job failed for feed %d: %s", feed.ID, err)
			continue
		}
		if len(res) > 0 {
			report[feed.ID] = res
		}
	}

	// 4. Generate user interest profile
	if err := BuildUserInterestProfile(); err != nil {
		log.Printf("[Maintenance] Failed to build user interest profile: %s", err)
	}

	// 5. Clean up old user interests snapshot records (older than 90 days)
	_, err = db.DB.Exec("DELETE FROM user_interests WHERE snapshot_date < date('now', '-90 days')")
	if err != nil {
		log.Printf("[Maintenance] Failed to clean up old snapshots: %s", err)
	} else {
		log.Println("[Maintenance] Successfully cleaned up old user interests snapshot records.")
	}

	// 6. Deduplicate raw_content where fulltext exists and compact database (VACUUM)
	cleanedCount, errCompact := crud.CompactDatabase(true)
	if errCompact != nil {
		log.Printf("[Maintenance] Database compaction warning: %s (cleaned %d entries)", errCompact, cleanedCount)
	} else {
		log.Printf("[Maintenance] Database compaction finished (cleaned %d redundant entries and vacuumed).", cleanedCount)
	}

	return report, nil
}

// Reset classification for recent uncategorized entries (last 14 days) so classifier can re-run without re-classifying old archives
func ResetUncategorizedEntriesClassification() error {
	cutoff14d := time.Now().UTC().AddDate(0, 0, -14).Format(time.RFC3339)
	_, err := db.DB.Exec(`
		UPDATE entries
		SET classified_at = NULL
		WHERE category_id IN (SELECT id FROM categories WHERE is_default = 1)
		  AND fetched_at >= ?
	`, cutoff14d)
	return err
}
