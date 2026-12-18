# services/compose/unlimited-ocr/Dockerfile
#
# Derives the Unlimited-OCR engine image from the purpose-built vLLM image,
# pinned by digest (citadel-cli#2347). Baidu publishes the custom modeling code
# and the no-repeat n-gram logits processor only inside that image, so stock
# vLLM cannot serve the model. The image does NOT ship two packages the remote
# modeling code imports, so a plain pull fails at model load with
#
#   ImportError: This modeling file requires the following packages that were
#   not found in your environment: addict, matplotlib.
#
# Add them in one small layer. The FROM digest is the registry index digest
# (multi-arch): pinning it keeps every node on the same engine even though the
# :unlimited-ocr tag floats. citadel materializes this file to
# <config>/services/unlimited-ocr/Dockerfile via services.WriteAuxFiles so the
# compose `build.context: ./unlimited-ocr` resolves on the node.
FROM docker.io/vllm/vllm-openai:unlimited-ocr@sha256:542961a42d9183813819a23ef3a8b50bfb4f5ef7b0fb4f8e4f56edd8445efb18

# Pin both packages: the derived layer is the only non-upstream content, so an
# unpinned install would make the same Dockerfile build different images on
# different days. pip leaves the image's existing numpy in place (matplotlib's
# numpy>=1.25 is already satisfied), so the vLLM stack is untouched.
RUN python3 -m pip install --no-cache-dir \
        'addict==2.4.0' \
        'matplotlib==3.11.2'
