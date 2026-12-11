package store

import "database/sql"

func (s *Store) AvatarVersions() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT id, version FROM avatars`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := make(map[string]string)
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		versions[id] = version
	}
	return versions, rows.Err()
}

func (s *Store) Avatar(id string) (string, error) {
	var photo string
	err := s.db.QueryRow(`SELECT photo FROM avatars WHERE id=?`, id).Scan(&photo)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return photo, err
}

func (s *Store) SetAvatar(id, photo, version string) error {
	var sessionID any = id
	if id == "user" {
		sessionID = nil
	}
	if photo == "" && sessionID != nil {
		_, err := s.db.Exec(`DELETE FROM avatars WHERE id=?`, id)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO avatars(id,session_id,photo,version) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET photo=excluded.photo,version=excluded.version`, id, sessionID, photo, version)
	return err
}
