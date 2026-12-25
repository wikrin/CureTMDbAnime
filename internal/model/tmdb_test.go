package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTMDBMarshalCoversAllDeclaredFields(t *testing.T) {
	for _, model := range []any{&Episode{}, &Season{}, &TVShow{}} {
		value := reflect.ValueOf(model).Elem()
		t.Run(value.Type().Name(), func(t *testing.T) {
			want, err := json.Marshal(fillTMDBFields(t, value))
			require.NoError(t, err)
			got, err := json.Marshal(model)
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(got))
		})
	}
}

// 按标签生成期望值，嵌套对象也独立构造，避免调用待验证的手写编码逻辑。
func fillTMDBFields(t *testing.T, value reflect.Value) map[string]any {
	t.Helper()
	want := make(map[string]any)
	for i := range value.NumField() {
		field := value.Field(i)
		info := value.Type().Field(i)
		name, _, _ := strings.Cut(info.Tag.Get("json"), ",")
		if !info.IsExported() || name == "-" {
			continue
		}
		if info.Name == "Other" {
			field.Set(reflect.ValueOf(map[string]any{"extra": value.Type().Name()}))
			want["extra"] = value.Type().Name()
			continue
		}
		require.NotEmpty(t, name, "%s 缺少 JSON 字段名", info.Name)
		if field.Kind() == reflect.Pointer {
			field.Set(reflect.New(field.Type().Elem()))
			field = field.Elem()
		}
		switch field.Interface().(type) {
		case int:
			want[name] = i + 1
		case float64:
			want[name] = float64(i) + 0.5
		case string:
			want[name] = name
		case []string:
			want[name] = []string{name}
		case map[string]any:
			want[name] = map[string]any{"key": name}
		case []map[string]any:
			want[name] = []map[string]any{{"key": name}}
		case []Episode, []Season:
			field.Set(reflect.MakeSlice(field.Type(), 1, 1))
			want[name] = []any{fillTMDBFields(t, field.Index(0))}
			continue
		default:
			t.Fatalf("请为 %s 补充 %s 类型的测试值", info.Name, field.Type())
		}
		field.Set(reflect.ValueOf(want[name]))
	}
	return want
}

func TestTMDBMarshalNestedFields(t *testing.T) {
	const input = `{
        "id": 1, "name": "剧名", "original_name": "Title", "overview": "show overview",
        "poster_path": "poster", "backdrop_path": "backdrop", "vote_average": 8.5,
        "first_air_date": "2024-01-01", "genres": [{"id": 16}], "origin_country": ["JP"],
        "external_ids": {"tvdb_id": 42}, "number_of_seasons": 1, "number_of_episodes": 1,
        "status": "Ended", "seasons": [{
            "id": 2, "name": "第一季", "overview": "season overview", "poster_path": "season-poster",
            "season_number": 1, "air_date": "2024-01-01", "vote_average": 0, "episode_count": 1,
            "images": {"posters": []}, "episodes": [{
                "id": 3, "name": "第一集", "overview": "episode overview", "air_date": "2024-01-01",
                "season_number": 1, "episode_number": 1, "still_path": "still", "runtime": 0,
                "guest_stars": [{"name": "客串"}]
            }]
        }]
    }`
	var data map[string]any
	require.NoError(t, json.Unmarshal([]byte(input), &data))
	var show TVShow
	require.NoError(t, show.Decode(data))
	got, err := json.Marshal(show)
	require.NoError(t, err)
	require.JSONEq(t, input, string(got))
}

func TestTMDBMarshalOptionalAndRequiredFields(t *testing.T) {
	for _, tt := range []struct {
		value any
		want  string
	}{
		{TVShow{}, `{"id":0,"seasons":null,"number_of_seasons":0,"number_of_episodes":0}`},
		{TVShow{Seasons: []Season{}, Genres: []map[string]any{}, OriginCountry: []string{}, ExternalIDs: map[string]any{}},
			`{"id":0,"seasons":[],"number_of_seasons":0,"number_of_episodes":0}`},
		{Season{Episodes: []Episode{}}, `{"id":0,"season_number":0}`},
		{Episode{}, `{"id":0,"episode_number":0,"season_number":0}`},
	} {
		got, err := json.Marshal(tt.value)
		require.NoError(t, err)
		require.JSONEq(t, tt.want, string(got))
	}
}

func TestTMDBMarshalFieldPrecedenceAndPrecision(t *testing.T) {
	extra := map[string]any{"id": 99, "name": "old", "overview": "fallback", "source_id": json.Number("9007199254740993")}
	empty := ""
	season := Season{
		Other:    map[string]any{"episodes": "old"},
		Episodes: []Episode{{Name: &empty, Other: extra}},
	}
	got, err := json.Marshal(season)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":0,"season_number":0,"episodes":[{
        "id":0,"episode_number":0,"season_number":0,"name":"","overview":"fallback","source_id":9007199254740993
    }]}`, string(got))
	require.Contains(t, string(got), `"source_id":9007199254740993`)
	require.Equal(t, "old", season.Other["episodes"])
	require.Equal(t, "old", extra["name"])
	require.Equal(t, 99, extra["id"])
}
