package ssvsigner

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/carlmjohnson/requests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ssvsigner/web3signer"
)

type SSVSignerClientSuite struct {
	suite.Suite
	server     *httptest.Server
	client     *Client
	logger     *zap.Logger
	mux        *http.ServeMux
	serverHits int
}

func (s *SSVSignerClientSuite) SetupTest() {
	var err error
	s.logger, err = zap.NewDevelopment()
	s.Require().NoError(err, "failed to create logger")

	s.mux = http.NewServeMux()
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serverHits++
		s.mux.ServeHTTP(w, r)
	}))
	s.client = NewClient(s.server.URL, WithLogger(s.logger))
	s.Require().NotNil(s.client)
}

func (s *SSVSignerClientSuite) TearDownTest() {
	s.server.Close()
	s.serverHits = 0
}

// resetMux resets the mux handler between test cases.
func (s *SSVSignerClientSuite) resetMux() {
	s.mux = http.NewServeMux()
	s.serverHits = 0
}

// assertErrorResult asserts that the error matches expectations.
func (s *SSVSignerClientSuite) assertErrorResult(err error, expectError, expectNoRequest bool, t *testing.T) {
	if expectError {
		require.Error(t, err)
	} else {
		require.NoError(t, err)
	}
	if expectNoRequest {
		assert.Equal(t, 0, s.serverHits)
	} else {
		assert.Equal(t, 1, s.serverHits)
	}
}

// writeJSONResponse writes a JSON response with the given status code and data.
func writeJSONResponse(w http.ResponseWriter, statusCode int, data interface{}) {
	w.WriteHeader(statusCode)

	if statusCode == http.StatusOK && data != nil {
		respBytes, err := json.Marshal(data)
		if err == nil {
			w.Write(respBytes)
			return
		}
	}

	// For non-OK status codes or marshal errors
	if statusCode == http.StatusUnprocessableEntity {
		w.Write([]byte("Decryption error"))
	} else if statusCode != http.StatusOK {
		w.Write([]byte("Server error"))
	}
}

func (s *SSVSignerClientSuite) TestAddValidators() {
	t := s.T()

	testCases := []struct {
		name               string
		shares             []ShareKeys
		expectedStatusCode int
		expectedResponse   web3signer.ImportKeystoreResponse
		expectStatuses     []web3signer.Status
		expectError        bool
		isDecryptionError  bool
		expectNoRequest    bool
	}{
		{
			name: "Success",
			shares: []ShareKeys{
				{
					EncryptedPrivKey: []byte("encrypted1"),
					PubKey:           phase0.BLSPubKey{1, 2, 3},
				},
			},
			expectedStatusCode: http.StatusOK,
			expectedResponse: web3signer.ImportKeystoreResponse{
				Data: []web3signer.KeyManagerResponseData{
					{
						Status:  web3signer.StatusImported,
						Message: "imported",
					},
				},
			},
			expectStatuses: []web3signer.Status{web3signer.StatusImported},
			expectError:    false,
		},
		{
			name: "DecryptionError",
			shares: []ShareKeys{
				{
					EncryptedPrivKey: []byte("bad_encrypted"),
					PubKey:           phase0.BLSPubKey{1, 2, 3},
				},
			},
			expectedStatusCode: http.StatusUnprocessableEntity,
			expectedResponse:   web3signer.ImportKeystoreResponse{},
			expectError:        true,
			isDecryptionError:  true,
		},
		{
			name: "ServerError",
			shares: []ShareKeys{
				{
					EncryptedPrivKey: []byte("encrypted"),
					PubKey:           phase0.BLSPubKey{1, 2, 3},
				},
			},
			expectedStatusCode: http.StatusInternalServerError,
			expectedResponse:   web3signer.ImportKeystoreResponse{},
			expectError:        true,
		},
		{
			name: "BadRequest",
			shares: []ShareKeys{
				{
					EncryptedPrivKey: []byte("encrypted"),
					PubKey:           phase0.BLSPubKey{1, 2, 3},
				},
			},
			expectedStatusCode: http.StatusBadRequest,
			expectedResponse:   web3signer.ImportKeystoreResponse{},
			expectError:        true,
		},
		{
			name:               "NoShares",
			shares:             []ShareKeys{},
			expectedStatusCode: http.StatusOK,
			expectedResponse: web3signer.ImportKeystoreResponse{
				Data: []web3signer.KeyManagerResponseData{},
			},
			expectStatuses: []web3signer.Status{},
			expectError:    false,
		},
		{
			name: "TooManyShares",
			shares: []ShareKeys{
				{
					EncryptedPrivKey: []byte("encrypted1"),
					PubKey:           phase0.BLSPubKey{1},
				},
				{
					EncryptedPrivKey: []byte("encrypted2"),
					PubKey:           phase0.BLSPubKey{2},
				},
				{
					EncryptedPrivKey: []byte("encrypted3"),
					PubKey:           phase0.BLSPubKey{3},
				},
				{
					EncryptedPrivKey: []byte("encrypted4"),
					PubKey:           phase0.BLSPubKey{4},
				},
				{
					EncryptedPrivKey: []byte("encrypted5"),
					PubKey:           phase0.BLSPubKey{5},
				},
				{
					EncryptedPrivKey: []byte("encrypted6"),
					PubKey:           phase0.BLSPubKey{6},
				},
				{
					EncryptedPrivKey: []byte("encrypted7"),
					PubKey:           phase0.BLSPubKey{7},
				},
				{
					EncryptedPrivKey: []byte("encrypted8"),
					PubKey:           phase0.BLSPubKey{8},
				},
				{
					EncryptedPrivKey: []byte("encrypted9"),
					PubKey:           phase0.BLSPubKey{9},
				},
				{
					EncryptedPrivKey: []byte("encrypted10"),
					PubKey:           phase0.BLSPubKey{10},
				},
				{
					EncryptedPrivKey: []byte("encrypted11"),
					PubKey:           phase0.BLSPubKey{11},
				},
			},
			expectedStatusCode: http.StatusOK,
			expectedResponse:   web3signer.ImportKeystoreResponse{},
			expectError:        true,
			expectNoRequest:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()
			s.mux.HandleFunc(PathValidators, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))

				body, err := io.ReadAll(r.Body)
				require.NoError(t, err, "Failed to read request body")
				defer r.Body.Close()

				var req AddValidatorRequest
				err = json.Unmarshal(body, &req)
				require.NoError(t, err, "Failed to unmarshal request body")

				require.Len(t, req.ShareKeys, len(tc.shares))

				for i, share := range tc.shares {
					assert.Equal(t, share.EncryptedPrivKey, req.ShareKeys[i].EncryptedPrivKey)
					assert.EqualValues(t, share.PubKey[:], req.ShareKeys[i].PubKey)
				}

				writeJSONResponse(w, tc.expectedStatusCode, tc.expectedResponse)
			})

			statuses, err := s.client.AddValidators(t.Context(), tc.shares...)
			s.assertErrorResult(err, tc.expectError, tc.expectNoRequest, t)
			var decryptErr ShareDecryptionError
			if tc.isDecryptionError {
				assert.ErrorAs(t, err, &decryptErr, "Expected a ShareDecryptionError")
			} else if tc.expectError {
				// 422 is the only malformed-share signal; any other failure (transport, 4xx, 5xx,
				// client-side validation) must not be classified as a decryption error.
				assert.NotErrorAs(t, err, &decryptErr,
					"non-422 error must not be classified as ShareDecryptionError")
			}
			assert.Equal(t, tc.expectStatuses, statuses)
		})
	}
}

func (s *SSVSignerClientSuite) TestRemoveValidators() {
	t := s.T()

	testCases := []struct {
		name               string
		pubKeys            []phase0.BLSPubKey
		expectedStatusCode int
		expectedResponse   web3signer.DeleteKeystoreResponse
		expectStatuses     []web3signer.Status
		expectError        bool
	}{
		{
			name: "Success",
			pubKeys: []phase0.BLSPubKey{
				{1, 2, 3},
			},
			expectedStatusCode: http.StatusOK,
			expectedResponse: web3signer.DeleteKeystoreResponse{
				Data: []web3signer.KeyManagerResponseData{
					{
						Status:  web3signer.StatusDeleted,
						Message: "deleted",
					},
				},
			},
			expectStatuses: []web3signer.Status{web3signer.StatusDeleted},
			expectError:    false,
		},
		{
			name: "ServerError",
			pubKeys: []phase0.BLSPubKey{
				{1, 2, 3},
			},
			expectedStatusCode: http.StatusInternalServerError,
			expectedResponse:   web3signer.DeleteKeystoreResponse{},
			expectError:        true,
		},
		{
			name:               "NoPubKeys",
			pubKeys:            []phase0.BLSPubKey{},
			expectedStatusCode: http.StatusOK,
			expectedResponse: web3signer.DeleteKeystoreResponse{
				Data: []web3signer.KeyManagerResponseData{},
			},
			expectStatuses: []web3signer.Status{},
			expectError:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()
			s.mux.HandleFunc(PathValidators, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodDelete, r.Method)
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))

				body, err := io.ReadAll(r.Body)
				require.NoError(t, err, "Failed to read request body")
				defer r.Body.Close()

				var req web3signer.DeleteKeystoreRequest
				err = json.Unmarshal(body, &req)
				require.NoError(t, err, "Failed to unmarshal request body")

				require.Len(t, req.Pubkeys, len(tc.pubKeys))

				for i, pubKey := range tc.pubKeys {
					assert.Equal(t, pubKey, req.Pubkeys[i])
				}

				writeJSONResponse(w, tc.expectedStatusCode, tc.expectedResponse)
			})

			statuses, err := s.client.RemoveValidators(t.Context(), tc.pubKeys...)
			s.assertErrorResult(err, tc.expectError, false, t)
			assert.Equal(t, tc.expectStatuses, statuses)
		})
	}
}

func (s *SSVSignerClientSuite) TestListValidators() {
	t := s.T()

	testCases := []struct {
		name               string
		expectedStatusCode int
		expectedResponse   interface{}
		expectedResult     []phase0.BLSPubKey
		expectError        bool
		errContains        string
	}{
		{
			name:               "Success", // TODO: fix
			expectedStatusCode: http.StatusOK,
			expectedResponse: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			expectedResult: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			expectError: false,
		},
		{
			name:               "EmptyList", // TODO: fix
			expectedStatusCode: http.StatusOK,
			expectedResponse:   web3signer.ListKeysResponse{},
			expectedResult:     web3signer.ListKeysResponse{},
			expectError:        false,
		},
		{
			name:               "ServerError",
			expectedStatusCode: http.StatusInternalServerError,
			expectedResponse:   nil,
			expectedResult:     nil,
			expectError:        true,
			// writeJSONResponse writes "Server error" as the body for non-OK statuses.
			errContains: "Server error",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()
			s.mux.HandleFunc(PathValidators, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodGet, r.Method)
				writeJSONResponse(w, tc.expectedStatusCode, tc.expectedResponse)
			})

			result, err := s.client.ListValidators(t.Context())

			if tc.expectError {
				require.Error(t, err, "Expected an error")
				if tc.errContains != "" {
					require.ErrorContains(t, err, tc.errContains,
						"Expected the error to include the server-provided reason")
				}
			} else {
				require.NoError(t, err, "Unexpected error")
				assert.Equal(t, tc.expectedResult, result)
			}
			assert.Equal(t, 1, s.serverHits, "Expected server to be hit once")
		})
	}
}

func (s *SSVSignerClientSuite) TestSign() {
	t := s.T()

	samplePubKey := phase0.BLSPubKey{1, 1, 1, 1}
	samplePayload := web3signer.SignRequest{
		Type: web3signer.TypeAttestation,
		ForkInfo: web3signer.ForkInfo{
			Fork: &phase0.Fork{
				PreviousVersion: phase0.Version{0, 0, 0, 0},
				CurrentVersion:  phase0.Version{1, 0, 0, 0},
				Epoch:           0,
			},
			GenesisValidatorsRoot: phase0.Root{},
		},
		Attestation: &phase0.AttestationData{
			Slot:            1,
			Index:           2,
			BeaconBlockRoot: phase0.Root{},
			Source: &phase0.Checkpoint{
				Epoch: 0,
				Root:  phase0.Root{},
			},
			Target: &phase0.Checkpoint{
				Epoch: 1,
				Root:  phase0.Root{},
			},
		},
	}

	testCases := []struct {
		name               string
		pubKey             phase0.BLSPubKey
		payload            web3signer.SignRequest
		expectedStatusCode int
		responseBody       string
		expectedResult     phase0.BLSSignature
		expectError        bool
		errContains        string
	}{
		{
			name:               "Success", // TODO: fix
			pubKey:             samplePubKey,
			payload:            samplePayload,
			expectedStatusCode: http.StatusOK,
			responseBody:       fmt.Sprintf(`{"signature":"%s"}`, "0x"+hex.EncodeToString(bytes.Repeat([]byte{1}, phase0.SignatureLength))),
			expectedResult:     phase0.BLSSignature(bytes.Repeat([]byte{1}, phase0.SignatureLength)),
			expectError:        false,
		},
		{
			name:               "InvalidSignature",
			pubKey:             samplePubKey,
			payload:            samplePayload,
			expectedStatusCode: http.StatusBadRequest,
			responseBody:       "invalid signature",
			expectError:        true,
			errContains:        "invalid signature",
		},
		{
			name:               "ServerError",
			pubKey:             samplePubKey,
			payload:            samplePayload,
			expectedStatusCode: http.StatusInternalServerError,
			responseBody:       "Server error",
			expectError:        true,
			errContains:        "Server error",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()
			s.mux.HandleFunc(PathValidatorsSign+tc.pubKey.String(), func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))

				body, err := io.ReadAll(r.Body)
				require.NoError(t, err, "Failed to read request body")
				defer r.Body.Close()

				var req web3signer.SignRequest
				err = json.Unmarshal(body, &req)
				require.NoError(t, err, "Failed to unmarshal request body")

				w.WriteHeader(tc.expectedStatusCode)
				w.Write([]byte(tc.responseBody))
			})

			result, err := s.client.Sign(t.Context(), tc.pubKey, tc.payload)

			if tc.expectError {
				require.Error(t, err, "Expected an error")
				if tc.errContains != "" {
					require.ErrorContains(t, err, tc.errContains,
						"Expected the error to include the server-provided reason")
				}
			} else {
				require.NoError(t, err, "Unexpected error")
				assert.Equal(t, tc.expectedResult, result)
			}
			assert.Equal(t, 1, s.serverHits, "Expected server to be hit once")
		})
	}
}

func (s *SSVSignerClientSuite) TestOperatorIdentity() {
	t := s.T()

	expectedIdentity := "operator_identity_key"

	testCases := []struct {
		name               string
		expectedStatusCode int
		expectedResult     string
		expectError        bool
	}{
		{
			name:               "Success",
			expectedStatusCode: http.StatusOK,
			expectedResult:     expectedIdentity,
			expectError:        false,
		},
		{
			name:               "ServerError",
			expectedStatusCode: http.StatusInternalServerError,
			expectError:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()
			s.mux.HandleFunc(PathOperatorIdentity, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodGet, r.Method)

				w.WriteHeader(tc.expectedStatusCode)
				if tc.expectedStatusCode == http.StatusOK {
					w.Write([]byte(tc.expectedResult))
				} else {
					w.Write([]byte("Server error"))
				}
			})

			result, err := s.client.OperatorIdentity(t.Context())

			if tc.expectError {
				require.Error(t, err, "Expected an error")
			} else {
				require.NoError(t, err, "Unexpected error")
				assert.Equal(t, tc.expectedResult, result)
			}
			assert.Equal(t, 1, s.serverHits, "Expected server to be hit once")
		})
	}
}

func (s *SSVSignerClientSuite) TestOperatorSign() {
	t := s.T()

	samplePayload := []byte(`{"data":"to_sign"}`)
	expectedSignature := []byte("signed_data")

	testCases := []struct {
		name               string
		payload            []byte
		expectedStatusCode int
		expectedResult     []byte
		expectError        bool
	}{
		{
			name:               "Success", // TODO: fix
			payload:            samplePayload,
			expectedStatusCode: http.StatusOK,
			expectedResult:     expectedSignature,
			expectError:        false,
		},
		{
			name:               "ServerError", // TODO: fix
			payload:            samplePayload,
			expectedStatusCode: http.StatusInternalServerError,
			expectError:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()
			s.mux.HandleFunc(PathOperatorSign, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)

				body, err := io.ReadAll(r.Body)
				require.NoError(t, err, "Failed to read request body")
				defer r.Body.Close()

				assert.Equal(t, tc.payload, body)

				w.WriteHeader(tc.expectedStatusCode)
				if tc.expectedStatusCode == http.StatusOK {
					w.Write(tc.expectedResult)
				} else {
					w.Write([]byte("Server error"))
				}
			})

			result, err := s.client.OperatorSign(t.Context(), tc.payload)

			if tc.expectError {
				require.Error(t, err, "Expected an error")
			} else {
				require.NoError(t, err, "Unexpected error")
				assert.Equal(t, tc.expectedResult, result)
			}
			assert.Equal(t, 1, s.serverHits, "Expected server to be hit once")
		})
	}
}

func (s *SSVSignerClientSuite) TestOperatorDataProtection() {
	t := s.T()

	payload := bytes.Repeat([]byte{0x23}, 32)
	encryptedPayload := bytes.Repeat([]byte{0x42}, 64)

	t.Run("encrypt success", func(t *testing.T) {
		s.resetMux()
		s.mux.HandleFunc(PathOperatorEncrypt, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			w.WriteHeader(http.StatusOK)
			w.Write(encryptedPayload)
		})

		result, err := s.client.OperatorEncrypt(t.Context(), payload)
		require.NoError(t, err)
		assert.Equal(t, encryptedPayload, result)
		assert.Equal(t, 1, s.serverHits)
	})

	t.Run("decrypt success", func(t *testing.T) {
		s.resetMux()
		s.mux.HandleFunc(PathOperatorDecrypt, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			w.WriteHeader(http.StatusOK)
			w.Write(payload)
		})

		result, err := s.client.OperatorDecrypt(t.Context(), encryptedPayload)
		require.NoError(t, err)
		assert.Equal(t, payload, result)
		assert.Equal(t, 1, s.serverHits)
	})

	t.Run("returns unsupported sentinel on encrypt 404", func(t *testing.T) {
		s.resetMux()
		s.mux.HandleFunc(PathOperatorEncrypt, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		_, err := s.client.OperatorEncrypt(t.Context(), payload)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrOperatorDataProtectionUnsupported)
		assert.Equal(t, 1, s.serverHits)
	})

	t.Run("returns unsupported sentinel on decrypt 404", func(t *testing.T) {
		s.resetMux()
		s.mux.HandleFunc(PathOperatorDecrypt, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		_, err := s.client.OperatorDecrypt(t.Context(), encryptedPayload)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrOperatorDataProtectionUnsupported)
		assert.Equal(t, 1, s.serverHits)
	})

	t.Run("keeps non-unsupported encrypt failures as request errors", func(t *testing.T) {
		s.resetMux()
		s.mux.HandleFunc(PathOperatorEncrypt, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})

		_, err := s.client.OperatorEncrypt(t.Context(), payload)
		require.Error(t, err)
		require.ErrorContains(t, err, "request failed")
		require.NotErrorIs(t, err, ErrOperatorDataProtectionUnsupported)
		assert.Equal(t, 1, s.serverHits)
	})

	t.Run("keeps non-unsupported decrypt failures as request errors", func(t *testing.T) {
		s.resetMux()
		s.mux.HandleFunc(PathOperatorDecrypt, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})

		_, err := s.client.OperatorDecrypt(t.Context(), encryptedPayload)
		require.Error(t, err)
		require.ErrorContains(t, err, "request failed")
		require.NotErrorIs(t, err, ErrOperatorDataProtectionUnsupported)
		assert.Equal(t, 1, s.serverHits)
	})
}

// TestMissingKeys tests the MissingKeys method which identifies keys present in local storage
// but missing from the remote SSV signer service. It verifies proper key difference calculation
// and error handling for various key combinations and server response scenarios.
func (s *SSVSignerClientSuite) TestMissingKeys() {
	t := s.T()

	testCases := []struct {
		name         string
		localKeys    []phase0.BLSPubKey
		remoteKeys   []phase0.BLSPubKey
		expectedKeys []phase0.BLSPubKey
		listError    bool
		expectError  bool
	}{
		{
			name: "NoMissingKeys",
			localKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			remoteKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
				{7, 8, 9},
			},
			expectedKeys: nil,
			listError:    false,
			expectError:  false,
		},
		{
			name: "SomeMissingKeys",
			localKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
				{10, 11, 12},
			},
			remoteKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{7, 8, 9},
			},
			expectedKeys: []phase0.BLSPubKey{
				{4, 5, 6},
				{10, 11, 12},
			},
			listError:   false,
			expectError: false,
		},
		{
			name: "AllMissingKeys",
			localKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			remoteKeys: []phase0.BLSPubKey{
				{7, 8, 9},
				{10, 11, 12},
			},
			expectedKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			listError:   false,
			expectError: false,
		},
		{
			name:         "EmptyLocalKeys",
			localKeys:    []phase0.BLSPubKey{},
			remoteKeys:   []phase0.BLSPubKey{{1, 2, 3}},
			expectedKeys: nil,
			listError:    false,
			expectError:  false,
		},
		{
			name: "EmptyRemoteKeys",
			localKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			remoteKeys: []phase0.BLSPubKey{},
			expectedKeys: []phase0.BLSPubKey{
				{1, 2, 3},
				{4, 5, 6},
			},
			listError:   false,
			expectError: false,
		},
		{
			name:         "ListValidatorsError",
			localKeys:    []phase0.BLSPubKey{{1, 2, 3}},
			remoteKeys:   nil,
			expectedKeys: nil,
			listError:    true,
			expectError:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s.resetMux()

			s.mux.HandleFunc(PathValidators, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodGet, r.Method)

				if tc.listError {
					w.WriteHeader(http.StatusInternalServerError)
					w.Write([]byte("Server error"))
					return
				}

				w.WriteHeader(http.StatusOK)
				respBytes, err := json.Marshal(tc.remoteKeys)
				require.NoError(t, err, "Failed to marshal response")
				w.Write(respBytes)
			})

			result, err := s.client.MissingKeys(t.Context(), tc.localKeys)

			if tc.expectError {
				require.Error(t, err, "Expected an error")
			} else {
				require.NoError(t, err, "Unexpected error")

				// create sets to compare results regardless of order
				expectedSet := make(map[phase0.BLSPubKey]struct{}, len(tc.expectedKeys))
				for _, key := range tc.expectedKeys {
					expectedSet[key] = struct{}{}
				}

				resultSet := make(map[phase0.BLSPubKey]struct{}, len(result))
				for _, key := range result {
					resultSet[key] = struct{}{}
				}

				assert.Equal(t, expectedSet, resultSet)
			}

			assert.Equal(t, 1, s.serverHits)
		})
	}
}

func (s *SSVSignerClientSuite) TestNew() {
	t := s.T()

	testCases := []struct {
		name            string
		baseURL         string
		expectedBaseURL string
	}{
		{
			name:            "NormalURL",
			baseURL:         "http://example.com",
			expectedBaseURL: "http://example.com",
		},
		{
			name:            "URLWithTrailingSlash",
			baseURL:         "http://example.com/",
			expectedBaseURL: "http://example.com",
		},
		{
			name:            "Empty",
			baseURL:         "",
			expectedBaseURL: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(tc.baseURL)

			assert.Equal(t, tc.expectedBaseURL, client.baseURL)
			assert.NotNil(t, client.httpClient)

			logger, _ := zap.NewDevelopment()
			clientWithLogger := NewClient(tc.baseURL, WithLogger(logger))

			assert.Equal(t, tc.expectedBaseURL, clientWithLogger.baseURL)
			assert.Equal(t, logger, clientWithLogger.logger)
		})
	}
}

func TestSSVSignerClientSuite(t *testing.T) {
	suite.Run(t, new(SSVSignerClientSuite))
}

func TestCustomHTTPClient(t *testing.T) {
	t.Parallel()

	customClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns: 100,
		},
	}

	withCustomClient := func(client *Client) {
		client.httpClient = customClient
	}

	logger, _ := zap.NewDevelopment()
	c := NewClient("http://example.com", WithLogger(logger), withCustomClient)

	assert.Equal(t, customClient, c.httpClient)
}

func TestRequestErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("Could not create hijacker")
		}

		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Fatal(err)
		}

		conn.Close()
	}))
	defer server.Close()

	logger, _ := zap.NewDevelopment()
	client := NewClient(server.URL, WithLogger(logger))

	_, err := client.AddValidators(t.Context(), ShareKeys{
		EncryptedPrivKey: []byte("test"),
		PubKey:           phase0.BLSPubKey{1, 1, 1},
	})
	assert.Error(t, err)

	_, err = client.RemoveValidators(t.Context(), phase0.BLSPubKey{1, 1, 1})
	assert.Error(t, err)

	_, err = client.Sign(t.Context(), phase0.BLSPubKey{1, 1, 1}, web3signer.SignRequest{})
	assert.Error(t, err)

	_, err = client.OperatorIdentity(t.Context())
	assert.Error(t, err)

	_, err = client.OperatorSign(t.Context(), []byte{1, 1, 1})
	assert.Error(t, err)
}

func TestResponseHandlingErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not valid json"))
	}))
	defer server.Close()

	logger, _ := zap.NewDevelopment()
	client := NewClient(server.URL, WithLogger(logger))

	_, err := client.AddValidators(t.Context(), ShareKeys{
		EncryptedPrivKey: []byte("test"),
		PubKey:           phase0.BLSPubKey{1, 1, 1},
	})
	assert.Error(t, err)

	_, err = client.RemoveValidators(t.Context(), phase0.BLSPubKey{1, 1, 1})
	assert.Error(t, err)
}

func TestNew(t *testing.T) {
	t.Parallel()

	logger, zapErr := zap.NewDevelopment()
	require.NoError(t, zapErr)

	testCases := []struct {
		name            string
		baseURL         string
		opts            []ClientOption
		expectedBaseURL string
		checkLogger     bool
		expectedLogger  *zap.Logger
	}{
		{
			name:            "NormalURL",
			baseURL:         "http://example.com",
			opts:            nil,
			expectedBaseURL: "http://example.com",
		},
		{
			name:            "URLWithTrailingSlash",
			baseURL:         "http://example.com/",
			expectedBaseURL: "http://example.com",
		},
		{
			name:            "Empty",
			baseURL:         "",
			expectedBaseURL: "",
		},
		{
			name:            "WithLogger",
			baseURL:         "http://localhost:9000",
			opts:            []ClientOption{WithLogger(logger)},
			expectedBaseURL: "http://localhost:9000",
			checkLogger:     true,
			expectedLogger:  logger,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newClient := NewClient(tc.baseURL, tc.opts...)
			require.NotNil(t, newClient)

			assert.Equal(t, tc.expectedBaseURL, newClient.baseURL)

			if tc.checkLogger && tc.expectedLogger != nil {
				assert.Equal(t, tc.expectedLogger, newClient.logger)
			} else {
				assert.NotNil(t, newClient.logger) // default noop logger
			}

			assert.NotNil(t, newClient.httpClient)
			assert.Equal(t, DefaultRequestTimeout, newClient.httpClient.Timeout)
		})
	}
}

func Test_ShareDecryptionError(t *testing.T) {
	t.Parallel()

	inner := errors.New("test error")
	var customErr error = ShareDecryptionError{Err: inner}

	var decErr ShareDecryptionError
	require.ErrorAs(t, customErr, &decErr, "ShareDecryptionError should be matchable via errors.As")
	require.Equal(t, inner, decErr.Err)
	require.ErrorIs(t, customErr, inner, "Unwrap should expose the wrapped error")

	// A plain error must not be classified as a ShareDecryptionError: errors.As must
	// match the concrete type, not every error.
	require.NotErrorAs(t, errors.New("plain error"), &decErr,
		"a plain error must not match ShareDecryptionError")

	// It must still match after wrapping, mirroring RemoteKeyManager.AddShare.
	wrapped := fmt.Errorf("add validator: %w", ShareDecryptionError{Err: inner})
	require.ErrorAs(t, wrapped, &decErr, "a wrapped ShareDecryptionError should still match")
}

func TestNewClient_TrimsTrailingSlashFromURL(t *testing.T) {
	t.Parallel()

	const inputURL = "https://test.example.com/"
	const expectedURL = "https://test.example.com"

	client := NewClient(inputURL)

	require.NotNil(t, client)
	assert.Equal(t, expectedURL, client.baseURL)
}

func Test_requestFailedErr(t *testing.T) {
	baseErr := errors.New("unexpected status: 500")

	t.Run("no body", func(t *testing.T) {
		err := requestFailedErr(baseErr, "")
		require.EqualError(t, err, "request failed: unexpected status: 500")
		require.ErrorIs(t, err, baseErr)
	})

	t.Run("information-free bodies are skipped", func(t *testing.T) {
		for _, body := range []string{"null", "{}", "  null  ", "\n"} {
			require.EqualError(t, requestFailedErr(baseErr, body), "request failed: unexpected status: 500")
		}
	})

	t.Run("zero-value success bodies carry no reason", func(t *testing.T) {
		// Older servers write the zero value of the success response on errors. These parse
		// as JSON but have no message, so no reason must be attached — in particular the
		// zero SignResponse, whose fixed-size BLSSignature array always serializes, giving
		// 210 bytes of hex zeros.
		signZero, err := json.Marshal(web3signer.SignResponse{})
		require.NoError(t, err)
		for _, body := range []string{
			string(signZero),
			`{"data":null}`,
			`{"signature":"0x0000000000","message":""}`,
		} {
			require.EqualError(t, requestFailedErr(baseErr, body),
				"request failed: unexpected status: 500",
				"body %q should not be surfaced as a reason", body)
		}
	})

	t.Run("body attached", func(t *testing.T) {
		err := requestFailedErr(baseErr, `{"message":"web3signer unavailable"}`)
		require.ErrorContains(t, err, "web3signer unavailable")
		require.ErrorIs(t, err, baseErr)
	})

	t.Run("json reason outside message is surfaced", func(t *testing.T) {
		// A JSON-speaking intermediary in front of ssv-signer (e.g. a gateway) can report its
		// own failure in a field other than "message". That's a real reason, not an older
		// signer's zero-value body, so it must be surfaced rather than dropped as a bare status.
		for _, body := range []string{
			`{"error":"upstream connect failure"}`,
			`{"message":"","detail":"bad gateway"}`,
		} {
			err := requestFailedErr(baseErr, body)
			require.ErrorContains(t, err, body, "body %q should be surfaced", body)
			require.ErrorIs(t, err, baseErr)
		}
	})

	t.Run("oversized body truncated", func(t *testing.T) {
		err := requestFailedErr(baseErr, strings.Repeat("x", maxErrBodyLen+100))
		require.ErrorContains(t, err, "...(truncated)")
		require.Less(t, len(err.Error()), maxErrBodyLen+100)
	})

	t.Run("over-cap body trimming under the cap is still marked truncated", func(t *testing.T) {
		// A body one byte over the cap with a whitespace tail: TrimSpace brings it back
		// under the cap, but the truncation marker must still appear.
		body := strings.Repeat("x", maxErrBodyLen-1) + "  "
		err := requestFailedErr(baseErr, body)
		require.ErrorContains(t, err, "...(truncated)")
	})
}

// TestAddValidatorsUnprocessableEntitySurfacesReason checks that a 422 from ssv-signer becomes a
// ShareDecryptionError that keeps the ResponseError chain intact (requests.HasStatusErr still
// works) and never collapses to an empty message, even with an empty upstream body.
func TestAddValidatorsUnprocessableEntitySurfacesReason(t *testing.T) {
	share := ShareKeys{EncryptedPrivKey: []byte("x"), PubKey: phase0.BLSPubKey{1}}

	t.Run("empty body yields status text, not an empty message", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}))
		t.Cleanup(server.Close)

		_, err := NewClient(server.URL).AddValidators(t.Context(), share)
		require.Error(t, err)

		var decryptErr ShareDecryptionError
		require.ErrorAs(t, err, &decryptErr)
		require.True(t, requests.HasStatusErr(err, http.StatusUnprocessableEntity))
		require.ErrorContains(t, err, "request failed")
	})

	t.Run("server reason is surfaced", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"failed to decrypt share"}`))
		}))
		t.Cleanup(server.Close)

		_, err := NewClient(server.URL).AddValidators(t.Context(), share)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to decrypt share")
		require.True(t, requests.HasStatusErr(err, http.StatusUnprocessableEntity))
	})
}

// TestErrorBodyCaptureIsBounded verifies a huge error response body is capped at read
// time, keeping the returned error bounded.
func TestErrorBodyCaptureIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		// The client stops reading past the cap and drops the connection, so this
		// write may fail partway through.
		_, _ = w.Write(bytes.Repeat([]byte("a"), 1<<20)) // 1 MiB
	}))
	t.Cleanup(server.Close)

	_, err := NewClient(server.URL).ListValidators(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, "...(truncated)")
	require.Less(t, len(err.Error()), 2*maxErrBodyLen)
}

// TestSignOldSignerZeroValueBodyNotSurfaced covers a mixed deployment where the node is
// upgraded before the signer: an older signer writes the zero-value success response on a
// Sign failure, which marshals to {"signature":"0x0…0"} (210 bytes) because a fixed-size
// BLSSignature array is always serialized. That body must not be surfaced as the reason —
// the status carries the signal instead.
func TestSignOldSignerZeroValueBodyNotSurfaced(t *testing.T) {
	zeroBody, err := json.Marshal(web3signer.SignResponse{})
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(zeroBody)
	}))
	t.Cleanup(server.Close)

	_, err = NewClient(server.URL).Sign(t.Context(), phase0.BLSPubKey{1}, web3signer.SignRequest{})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "signature")
	require.NotContains(t, err.Error(), "0x00000")
	require.True(t, requests.HasStatusErr(err, http.StatusInternalServerError))
	require.ErrorContains(t, err, "request failed")
}

// TestSignSurfacesIntermediaryReason is the counterpart to the zero-value case above: a
// JSON-speaking intermediary in front of ssv-signer (e.g. a gateway) reports its failure in a
// field other than "message". That's a real reason, not a zero-value body, so it must reach the
// caller rather than collapse to a bare status.
func TestSignSurfacesIntermediaryReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"upstream connect failure"}`))
	}))
	t.Cleanup(server.Close)

	_, err := NewClient(server.URL).Sign(t.Context(), phase0.BLSPubKey{1}, web3signer.SignRequest{})
	require.Error(t, err)
	require.ErrorContains(t, err, "upstream connect failure")
	require.True(t, requests.HasStatusErr(err, http.StatusBadGateway))
}

// TestIsRefusal: a 4xx answer is a refusal, except 408 and 429, which report a slow or overloaded
// server, as a 5xx or a failed connection does. It holds through the node's wrapping of the error.
func TestIsRefusal(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		status int
		want   bool
	}{
		{http.StatusBadRequest, true},
		{http.StatusNotFound, true},
		{http.StatusPreconditionFailed, true},
		{http.StatusRequestTimeout, false},
		{http.StatusTooManyRequests, false},
		{http.StatusInternalServerError, false},
		{http.StatusGatewayTimeout, false},
	} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"message":"no"}`))
			}))
			t.Cleanup(server.Close)

			_, err := NewClient(server.URL).Sign(t.Context(), phase0.BLSPubKey{1}, web3signer.SignRequest{})
			require.Error(t, err)
			require.Equal(t, tt.want, IsRefusal(fmt.Errorf("remote signer: %w", err)))
		})
	}

	t.Run("failed connection", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()

		_, err := NewClient(server.URL).Sign(t.Context(), phase0.BLSPubKey{1}, web3signer.SignRequest{})
		require.Error(t, err)
		require.False(t, IsRefusal(err))
	})
}

// TestClientErrorOmitsHandledRecoveryPhrase guards against errBodyValidator reintroducing
// the requests.ValidatorHandler "handled recovery from invalid response" phrase. Capturing
// the error body is the normal failure path here, so the phrase would otherwise be prefixed
// onto every returned error — including the startup ListValidators path this PR improves —
// while the actual server reason must still come through.
func TestClientErrorOmitsHandledRecoveryPhrase(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"web3signer down"}`))
	}))
	t.Cleanup(server.Close)

	_, err := NewClient(server.URL).ListValidators(t.Context())
	require.Error(t, err)
	require.False(t, errors.Is(err, requests.ErrInvalidHandled))
	require.NotContains(t, err.Error(), "handled recovery from invalid response")
	require.ErrorContains(t, err, "web3signer down")
	require.True(t, requests.HasStatusErr(err, http.StatusInternalServerError))
}
